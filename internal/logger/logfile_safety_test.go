package logger

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"go.uber.org/zap/zapcore"
)

func resetLoggerForTest(t *testing.T) {
	t.Helper()

	loggerMu.Lock()
	log = nil
	loggerMu.Unlock()

	t.Cleanup(func() {
		loggerMu.Lock()
		log = nil
		loggerMu.Unlock()
	})
}

// TestGet_LazyInitCreatesNoFile confirms the lazy default logger leaves no
// file behind, because it runs before --no-log has been read.
func TestGet_LazyInitCreatesNoFile(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	resetLoggerForTest(t)

	if Get() == nil {
		t.Fatal("Get() returned nil")
	}

	entries, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}

	if len(entries) != 0 {
		t.Errorf("lazy init created %d entries under the temp dir, want 0", len(entries))
	}
}

// TestCreateFileCore_SameSecondNamesDiffer confirms loggers started in the
// same second never share a file.
func TestCreateFileCore_SameSecondNamesDiffer(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg := Config{LogDir: dir, BlocName: "b", Command: "show"}
	enc := zapcore.EncoderConfig{MessageKey: "msg"}

	for range 5 {
		_, err := createFileCore(cfg, enc)
		if err != nil {
			t.Fatalf("createFileCore: %v", err)
		}
	}

	files, err := os.ReadDir(filepath.Join(dir, "b", "logs", "show"))
	if err != nil {
		t.Fatal(err)
	}

	if len(files) != 5 {
		t.Errorf("got %d log files, want 5 distinct", len(files))
	}
}

// TestInitialize_UnopenableLogWarnsOnce confirms an unusable log location
// does not fail Initialize, warns once on stderr, and leaves a working logger.
func TestInitialize_UnopenableLogWarnsOnce(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")

	err := os.WriteFile(blocker, []byte("x"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer

	oldWriter := warnWriter
	warnWriter = &buf
	warnOnce = sync.Once{}

	t.Cleanup(func() {
		warnWriter = oldWriter
		warnOnce = sync.Once{}
	})

	resetLoggerForTest(t)

	cfg := Config{LogDir: blocker, BlocName: "b", Command: "show"}

	for range 2 {
		err = Initialize(cfg)
		if err != nil {
			t.Fatalf("Initialize returned %v, want nil", err)
		}
	}

	if Get() == nil {
		t.Fatal("no logger after failed file open")
	}

	Get().Info("still works")

	if got := strings.Count(buf.String(), "warning:"); got != 1 {
		t.Errorf("got %d warnings, want exactly 1: %q", got, buf.String())
	}
}
