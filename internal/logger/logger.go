// Package logger provides structured file-based logging for the OCFP CLI using zap.
package logger

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/security"
	"github.com/fivetwenty-io/ocfp-cli/internal/writeguard"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// Log directory and file permission constants.
const (
	// LogDirMode is the file permission mode for log directories.
	LogDirMode = 0750
	// LogFileMode is the file permission mode for log files.
	LogFileMode = 0600
)

var (
	// Global logger instance.
	log *zap.SugaredLogger //nolint:gochecknoglobals // shared logger singleton

	// Atom for dynamic log level changes.
	atom zap.AtomicLevel //nolint:gochecknoglobals // shared logging level controller

	loggerMu sync.RWMutex //nolint:gochecknoglobals // shared mutex for thread-safe logger access

	// warnWriter receives the one-time warning printed when the log file
	// cannot be opened.
	warnWriter io.Writer = os.Stderr //nolint:gochecknoglobals // swapped by tests

	// warnOnce limits that warning to one per process.
	warnOnce sync.Once //nolint:gochecknoglobals // once-per-process warning
)

// logFileCreateAttempts bounds the retries when a generated log file name
// is already taken.
const logFileCreateAttempts = 8

// Logger type alias for consistent usage across the codebase.
type Logger = *zap.SugaredLogger

// Config holds logger configuration.
type Config struct {
	Level      string
	Debug      bool
	Verbose    bool
	Trace      bool
	NoLog      bool
	LogDir     string
	BlocName   string
	Command    string
	Subcommand string // Subcommand name for hierarchical commands (e.g., "sync" in "state sync")
	RequestID  string
	DirectorID string
}

// Initialize sets up the global logger.
func Initialize(cfg Config) error {
	loggerMu.Lock()
	defer loggerMu.Unlock()

	// Determine log level
	level := determineLogLevel(cfg)
	atom = zap.NewAtomicLevelAt(level)

	// Create encoder config
	encoderConfig := zapcore.EncoderConfig{
		TimeKey:             "timestamp",
		LevelKey:            "level",
		NameKey:             "logger",
		CallerKey:           "caller",
		FunctionKey:         zapcore.OmitKey,
		MessageKey:          "msg",
		StacktraceKey:       "stacktrace",
		SkipLineEnding:      false,
		LineEnding:          zapcore.DefaultLineEnding,
		EncodeLevel:         zapcore.CapitalLevelEncoder,
		EncodeTime:          zapcore.ISO8601TimeEncoder,
		EncodeDuration:      zapcore.SecondsDurationEncoder,
		EncodeCaller:        zapcore.ShortCallerEncoder,
		EncodeName:          zapcore.FullNameEncoder,
		NewReflectedEncoder: nil,
		ConsoleSeparator:    "",
	}

	// Always log to file (JSON) only; stdout/stderr reserved for user UX.
	// When NoLog is set the caller has opted out of file logging entirely
	// (used by short-lived commands that produce no useful trace), so
	// install a no-op core instead of creating a log file.
	cores := make([]zapcore.Core, 0, 1)

	if cfg.NoLog {
		cores = append(cores, zapcore.NewNopCore())
	} else {
		fileCore, err := createFileCore(cfg, encoderConfig)
		if err != nil {
			// A log file that cannot be opened must never stop a command.
			// Warn once and carry on without a file.
			warnOnce.Do(func() {
				_, _ = fmt.Fprintf(warnWriter, "warning: logging to file disabled: %v\n", err)
			})

			fileCore = zapcore.NewNopCore()
		}

		cores = append(cores, fileCore)
	}

	// Create the logger, scrubbing secret-bearing fields before they reach
	// the file core.
	core := newRedactingCore(zapcore.NewTee(cores...))
	zapLogger := zap.New(core, zap.AddCaller(), zap.AddStacktrace(zapcore.ErrorLevel))

	// Add context fields
	if cfg.RequestID != "" {
		zapLogger = zapLogger.With(zap.String("request_id", cfg.RequestID))
	}

	if cfg.DirectorID != "" {
		zapLogger = zapLogger.With(zap.String("director_id", cfg.DirectorID))
	}

	if cfg.BlocName != "" {
		zapLogger = zapLogger.With(zap.String("bloc", cfg.BlocName))
	}

	log = zapLogger.Sugar()

	// Replace global logger
	zap.ReplaceGlobals(zapLogger)

	return nil
}

// createFileCore creates a file logging core.
//
//nolint:ireturn // returning zapcore.Core interface is intentional (zap API)
func createFileCore(cfg Config, encoderConfig zapcore.EncoderConfig) (zapcore.Core, error) {
	// Place logs under {bloc}/logs/{command}/[{subcommand}/], resolved from
	// resolveLogsDir (StateHome()/[{bloc}/]logs by default).
	logsDir := resolveLogsDir(cfg)

	// Build path components
	pathParts := []string{logsDir, cfg.Command}

	// Add subcommand directory if present
	if cfg.Subcommand != "" {
		pathParts = append(pathParts, cfg.Subcommand)
	}

	dir := filepath.Join(pathParts...)

	writeguard.Check("logger file", dir)

	err := os.MkdirAll(dir, LogDirMode)
	if err != nil {
		return nil, fmt.Errorf("failed to create log directory: %w", err)
	}

	file, err := openUniqueLogFile(cfg, dir)
	if err != nil {
		return nil, err
	}

	// Create JSON encoder for file output
	jsonEncoder := zapcore.NewJSONEncoder(encoderConfig)

	return zapcore.NewCore(jsonEncoder, zapcore.AddSync(file), atom), nil
}

// openUniqueLogFile creates a log file in dir that no other process owns.
// The name carries the timestamp, the pid, and the request ID when there is
// one. The file is created with O_EXCL, so a name another process or user
// already holds is never shared; on a collision a random suffix is added
// and the create is retried.
func openUniqueLogFile(cfg Config, dir string) (*os.File, error) {
	timestamp := time.Now().Format("20060102-150405")
	base := fmt.Sprintf("%s-%d", timestamp, os.Getpid())

	if cfg.RequestID != "" {
		base = fmt.Sprintf("%s-%s", base, cfg.RequestID)
	}

	var lastErr error

	for attempt := range logFileCreateAttempts {
		name := base

		if attempt > 0 {
			suffix := make([]byte, 4)

			_, err := rand.Read(suffix)
			if err != nil {
				return nil, fmt.Errorf("failed to name log file: %w", err)
			}

			name = base + "-" + hex.EncodeToString(suffix)
		}

		logPath := filepath.Join(dir, name+".log")

		err := security.ValidatePath(logPath)
		if err != nil {
			return nil, fmt.Errorf("invalid log path: %w", err)
		}

		file, err := os.OpenFile(logPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND, LogFileMode) // #nosec G304 - logPath is validated above
		if err == nil {
			return file, nil
		}

		lastErr = err

		if !errors.Is(err, os.ErrExist) {
			break
		}
	}

	return nil, fmt.Errorf("failed to open log file: %w", lastErr)
}

// resolveLogsDir resolves the {bloc}/logs (or bare logs, when BlocName is
// empty) directory that per-command log subdirectories are created under.
//
// When cfg.LogDir is set, the caller already made its own base-directory
// decision (e.g. config.StateHome() or config.GetLogDir()), so it is
// honored as-is, with only the bloc/logs suffix appended here.
//
// When cfg.LogDir is empty (root.go's PersistentPreRunE never sets it),
// this falls back to the state-class root with the same dual-read
// fallback every sibling call site uses (see vault.go's inception vault
// log dir resolution): prefer the XDG state directory, but read from the
// pre-migration ~/.ocfp/{bloc}/logs directory when only that exists. Without
// this, a bloc with unmigrated logs would have its logs split across two
// roots depending on which code path initialized the logger for a given
// command.
func resolveLogsDir(cfg Config) string {
	if cfg.LogDir != "" {
		if cfg.BlocName != "" {
			return filepath.Join(cfg.LogDir, cfg.BlocName, "logs")
		}

		return filepath.Join(cfg.LogDir, "logs")
	}

	newBase := config.StateHome()
	legacyBase := config.OcfpHome()

	if cfg.BlocName != "" {
		newBase = filepath.Join(newBase, cfg.BlocName, "logs")
		legacyBase = filepath.Join(legacyBase, cfg.BlocName, "logs")
	} else {
		newBase = filepath.Join(newBase, "logs")
		legacyBase = filepath.Join(legacyBase, "logs")
	}

	resolved, _ := config.ResolveExisting(newBase, legacyBase)

	return resolved
}

// determineLogLevel determines the log level based on configuration.
func determineLogLevel(cfg Config) zapcore.Level {
	if cfg.Trace {
		return zapcore.DebugLevel // Zap doesn't have trace, use debug
	}

	if cfg.Debug {
		return zapcore.DebugLevel
	}

	if cfg.Verbose {
		return zapcore.InfoLevel
	}

	// Parse configured level
	switch strings.ToLower(cfg.Level) {
	case "debug":
		return zapcore.DebugLevel
	case "info":
		return zapcore.InfoLevel
	case "warn", "warning":
		return zapcore.WarnLevel
	case "error":
		return zapcore.ErrorLevel
	case "fatal":
		return zapcore.FatalLevel
	default:
		return zapcore.InfoLevel
	}
}

// SetLevel dynamically changes the log level.
func SetLevel(level string) {
	var zapLevel zapcore.Level

	err := zapLevel.UnmarshalText([]byte(level))
	if err != nil {
		return
	}

	// atom is a zap.AtomicLevel whose SetLevel is internally
	// goroutine-safe (atomic store). No outer mutex required, and
	// taking RLock here was misleading because the operation is a
	// conceptual write of the level value.
	atom.SetLevel(zapLevel)
}

// Get returns the global logger instance.
func Get() *zap.SugaredLogger {
	loggerMu.RLock()

	current := log

	loggerMu.RUnlock()

	if current != nil {
		return current
	}

	// Initialize with defaults if not already initialized. This runs before
	// the command line has been read, so it must not create a log file that
	// --no-log would have prevented; the command's own Initialize call
	// installs the file core once the flags are known.
	err := Initialize(Config{
		Level:      "info",
		Debug:      false,
		Verbose:    false,
		Trace:      false,
		NoLog:      true,
		LogDir:     os.TempDir(),
		BlocName:   "",
		Command:    "",
		Subcommand: "",
		RequestID:  "",
		DirectorID: "",
	})
	if err != nil {
		panic(fmt.Errorf("failed to initialize logger: %w", err))
	}

	loggerMu.RLock()
	defer loggerMu.RUnlock()

	return log
}

// Debug logs a debug message.
func Debug(args ...interface{}) {
	Get().Debug(args...)
}

// Debugf logs a formatted debug message.
func Debugf(format string, args ...interface{}) {
	Get().Debugf(format, args...)
}

// Debugw logs a debug message with structured key-value pairs.
func Debugw(msg string, keysAndValues ...interface{}) {
	Get().Debugw(msg, keysAndValues...)
}

// Info logs an info message.
func Info(args ...interface{}) {
	Get().Info(args...)
}

// Infof logs a formatted info message.
func Infof(format string, args ...interface{}) {
	Get().Infof(format, args...)
}

// Infow logs an info message with structured key-value pairs.
func Infow(msg string, keysAndValues ...interface{}) {
	Get().Infow(msg, keysAndValues...)
}

// Warn logs a warning message.
func Warn(args ...interface{}) {
	Get().Warn(args...)
}

// Warnf logs a formatted warning message.
func Warnf(format string, args ...interface{}) {
	Get().Warnf(format, args...)
}

// Warnw logs a warning message with structured key-value pairs.
func Warnw(msg string, keysAndValues ...interface{}) {
	Get().Warnw(msg, keysAndValues...)
}

// Error logs an error message.
func Error(args ...interface{}) {
	Get().Error(args...)
}

// Errorf logs a formatted error message.
func Errorf(format string, args ...interface{}) {
	Get().Errorf(format, args...)
}

// Errorw logs an error message with structured key-value pairs.
func Errorw(msg string, keysAndValues ...interface{}) {
	Get().Errorw(msg, keysAndValues...)
}

// Fatal logs a fatal message and exits.
func Fatal(args ...interface{}) {
	Get().Fatal(args...)
}

// Fatalf logs a formatted fatal message and exits.
func Fatalf(format string, args ...interface{}) {
	Get().Fatalf(format, args...)
}

// With creates a child logger with additional fields.
func With(fields ...interface{}) *zap.SugaredLogger {
	return Get().With(fields...)
}

// WithRequestID creates a logger with request ID context.
func WithRequestID(requestID string) *zap.SugaredLogger {
	return Get().With("request_id", requestID)
}

// WithBloc creates a logger with bloc context.
func WithBloc(blocName string) *zap.SugaredLogger {
	return Get().With("bloc", blocName)
}

// WithOperation creates a logger with operation context.
func WithOperation(operation string) *zap.SugaredLogger {
	return Get().With("operation", operation)
}

// Sync flushes any buffered log entries.
func Sync() error {
	loggerMu.RLock()
	defer loggerMu.RUnlock()

	if log == nil {
		return nil
	}

	err := log.Sync()
	if err != nil {
		return fmt.Errorf("failed to sync logger: %w", err)
	}

	return nil
}
