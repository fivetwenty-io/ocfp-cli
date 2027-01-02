// Package state manages OCFP bloc state persistence, backup, reconciliation, and resource tracking.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
	"github.com/fivetwenty-io/ocfp-cli/internal/security"
	"github.com/fivetwenty-io/ocfp-cli/internal/writeguard"
	yaml "github.com/fivetwenty-io/ocfp-cli/internal/yamlsafe"
)

const (
	// File permissions for state management.
	stateDirMode  = 0750
	stateFileMode = 0600
)

// State represents the current state of an OCFP environment.
type State struct {
	Version      string                 `json:"version"      yaml:"version"`
	BlocName     string                 `json:"blocName"     yaml:"blocName"`
	Provider     string                 `json:"provider"     yaml:"provider"`
	Region       string                 `json:"region"       yaml:"region"`
	CreatedAt    time.Time              `json:"createdAt"    yaml:"createdAt"`
	UpdatedAt    time.Time              `json:"updatedAt"    yaml:"updatedAt"`
	Resources    map[string]*Resource   `json:"resources"    yaml:"resources"`
	Outputs      map[string]interface{} `json:"outputs"      yaml:"outputs"`
	Dependencies map[string][]string    `json:"dependencies" yaml:"dependencies"`
}

// Resource represents a managed resource.
type Resource struct {
	ID         string                 `json:"id"         yaml:"id"`
	Type       string                 `json:"type"       yaml:"type"`
	Name       string                 `json:"name"       yaml:"name"`
	Provider   string                 `json:"provider"   yaml:"provider"`
	State      string                 `json:"state"      yaml:"state"`
	Properties map[string]interface{} `json:"properties" yaml:"properties"`
	Tags       map[string]string      `json:"tags"       yaml:"tags"`
	CreatedAt  time.Time              `json:"createdAt"  yaml:"createdAt"`
	UpdatedAt  time.Time              `json:"updatedAt"  yaml:"updatedAt"`
}

// Manager handles state persistence and retrieval.
type Manager struct {
	stateDir string
	current  *State
	mu       sync.RWMutex
}

// GetStateDir returns the standard state directory path for a given bloc.
// Resolves under config.StateHome() (OCFP_HOME when set, else
// $XDG_STATE_HOME/ocfp or the ~/.local/state/ocfp default), with a
// dual-read fallback to the pre-migration ~/.ocfp/{blocName}/state
// directory when only that exists.
func GetStateDir(blocName string) (string, error) {
	if blocName == "" {
		return "", ErrBlocNameEmpty
	}

	stateHome := config.StateHome()
	if stateHome == "" {
		return "", config.ErrOcfpHomeNotFound
	}

	newPath := filepath.Join(stateHome, blocName, "state")
	legacyPath := filepath.Join(config.OcfpHome(), blocName, "state")

	path, _ := config.ResolveExisting(newPath, legacyPath)

	return path, nil
}

// NewManager creates a new state manager.
// If stateDir is empty, it defaults to the state directory under
// config.StateHome(), with a dual-read fallback to the pre-migration
// ~/.ocfp/state/ directory when only that exists. For bloc-specific
// operations, use GetStateDir(blocName) to get the proper path.
func NewManager(stateDir string) (*Manager, error) {
	stateDir, err := resolveStateDir(stateDir)
	if err != nil {
		return nil, err
	}

	writeguard.Check("state.NewManager", stateDir)

	// Ensure state directory exists
	err = os.MkdirAll(stateDir, stateDirMode)
	if err != nil {
		return nil, fmt.Errorf("failed to create state directory: %w", err)
	}

	return &Manager{
		stateDir: stateDir,
		current:  nil,
		mu:       sync.RWMutex{},
	}, nil
}

// PreviewManager is the read-only form of NewManager, for a caller that
// must not write, such as a dry run. It returns the error that NewManager
// would return for stateDir, and otherwise a manager for it, but it never
// creates the directory. A directory that NewManager would create counts as
// present, and Load reads it as empty. It checks what MkdirAll checks
// before it creates anything, which is that no part of the path is a file.
// It leaves to the real run what only creating the directory checks, such
// as permission to write its parent.
func PreviewManager(stateDir string) (*Manager, error) {
	stateDir, err := resolveStateDir(stateDir)
	if err != nil {
		return nil, err
	}

	err = mkdirAllError(stateDir)
	if err != nil {
		return nil, fmt.Errorf("failed to create state directory: %w", err)
	}

	return &Manager{
		stateDir: stateDir,
		current:  nil,
		mu:       sync.RWMutex{},
	}, nil
}

// resolveStateDir returns stateDir, or the default state directory when it
// is empty, as NewManager describes.
func resolveStateDir(stateDir string) (string, error) {
	if stateDir != "" {
		return stateDir, nil
	}

	stateHome := config.StateHome()
	if stateHome == "" {
		return "", config.ErrOcfpHomeNotFound
	}

	newPath := filepath.Join(stateHome, "state")
	legacyPath := filepath.Join(config.OcfpHome(), "state")

	resolved, _ := config.ResolveExisting(newPath, legacyPath)

	return resolved, nil
}

// mkdirAllError returns the error that os.MkdirAll(path) returns because
// path, or the nearest part of it that exists, isn't a directory. It walks
// the path the way MkdirAll does and creates nothing. It returns nil where
// MkdirAll would go on to create the missing directories.
func mkdirAllError(path string) error {
	info, err := os.Stat(path)
	if err == nil {
		if info.IsDir() {
			return nil
		}

		return &fs.PathError{Op: "mkdir", Path: path, Err: syscall.ENOTDIR}
	}

	// An entry that Stat can't follow, such as a dangling symbolic link or
	// a loop, still exists, so MkdirAll's Mkdir fails on it with EEXIST,
	// and Lstat then shows it isn't a directory.
	_, lstatErr := os.Lstat(path)
	if lstatErr == nil {
		return &fs.PathError{Op: "mkdir", Path: path, Err: syscall.EEXIST}
	}

	// MkdirAll strips trailing separators and the last element to find the
	// parent, and it stops at the volume name.
	i := len(path) - 1
	for i >= 0 && os.IsPathSeparator(path[i]) {
		i--
	}

	for i >= 0 && !os.IsPathSeparator(path[i]) {
		i--
	}

	if i < 0 {
		i = 0
	}

	parent := path[:i]
	if len(parent) > len(filepath.VolumeName(path)) {
		return mkdirAllError(parent)
	}

	return nil
}

// Load loads state for a specific bloc.
func (m *Manager) Load(blocName string) (*State, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	statePath := m.getStatePath(blocName)

	// Check if state file exists
	_, err := os.Stat(statePath)
	if os.IsNotExist(err) {
		// Create new state
		state := &State{
			Version:      "1.0",
			BlocName:     blocName,
			Provider:     "",
			Region:       "",
			CreatedAt:    time.Now(),
			UpdatedAt:    time.Now(),
			Resources:    make(map[string]*Resource),
			Outputs:      make(map[string]interface{}),
			Dependencies: make(map[string][]string),
		}
		m.current = state

		return state, nil
	}

	// Load existing state
	err = security.ValidateConfigPath(statePath)
	if err != nil {
		return nil, fmt.Errorf("invalid state path: %w", err)
	}

	data, err := os.ReadFile(statePath) // #nosec G304 - statePath is validated above
	if err != nil {
		return nil, fmt.Errorf("failed to read state file: %w", err)
	}

	var state State

	err = json.Unmarshal(data, &state)
	if err != nil {
		// Try YAML format
		err = yaml.Unmarshal(data, &state)
		if err != nil {
			return nil, fmt.Errorf("failed to parse state file %s: %w", statePath, err)
		}
	}

	m.current = &state
	logger.Debugf("Loaded state for bloc %s with %d resources", blocName, len(state.Resources))

	return &state, nil
}

// Save persists the current state.
func (m *Manager) Save() error {
	// Hold a write lock: Save mutates m.current.UpdatedAt below, so an
	// RLock would be a data race against any other goroutine reading
	// m.current.
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.current == nil {
		return ErrNoStateLoaded
	}

	m.current.UpdatedAt = time.Now()

	data, err := json.MarshalIndent(m.current, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal state: %w", err)
	}

	statePath := m.getStatePath(m.current.BlocName)

	previous, err := os.ReadFile(statePath) // #nosec G304 -- manager derives the state path within its configured directory.
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to read previous state: %w", err)
	}

	if err == nil {
		if err = atomicStateWrite(statePath+".backup", previous); err != nil {
			return fmt.Errorf("failed to preserve state backup: %w", err)
		}
	}

	if err = atomicStateWrite(statePath, data); err != nil {
		return fmt.Errorf("failed to write state file: %w", err)
	}

	logger.Debugf("Saved state for bloc %s with %d resources", m.current.BlocName, len(m.current.Resources))

	return nil
}

// AddResource adds or updates a resource in the state.
func (m *Manager) AddResource(resource *Resource) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.current == nil {
		return ErrNoStateLoaded
	}

	if resource.ID == "" {
		return ErrResourceIDRequired
	}

	// Generate resource key
	key := fmt.Sprintf("%s.%s", resource.Type, resource.Name)

	// Check if resource exists
	if existing, ok := m.current.Resources[key]; ok {
		// Update existing resource. The id is part of that: resources are
		// keyed by type and name so a guest can be replaced while keeping
		// its name, and a recycle rewrites this record to name the
		// replacement. Leaving the old id in place aims the next teardown
		// at a VMID that no longer exists.
		existing.ID = resource.ID
		existing.State = resource.State
		existing.Properties = resource.Properties
		existing.Tags = resource.Tags
		existing.UpdatedAt = time.Now()

		logger.Debugf("Updated resource %s in state", key)
	} else {
		// Add new resource
		resource.CreatedAt = time.Now()
		resource.UpdatedAt = time.Now()
		m.current.Resources[key] = resource
		logger.Debugf("Added resource %s to state", key)
	}

	return nil
}

// RemoveResource removes a resource from the state.
func (m *Manager) RemoveResource(resourceType, resourceName string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.current == nil {
		return ErrNoStateLoaded
	}

	key := fmt.Sprintf("%s.%s", resourceType, resourceName)

	if _, ok := m.current.Resources[key]; !ok {
		return ErrResourceNotFound(key)
	}

	delete(m.current.Resources, key)

	// Remove from dependencies
	delete(m.current.Dependencies, key)

	for resourceKey, deps := range m.current.Dependencies {
		filtered := make([]string, 0, len(deps))

		for _, dep := range deps {
			if dep != key {
				filtered = append(filtered, dep)
			}
		}

		m.current.Dependencies[resourceKey] = filtered
	}

	logger.Debugf("Removed resource %s from state", key)

	return nil
}

// GetResource retrieves a resource from the state.
func (m *Manager) GetResource(resourceType, resourceName string) (*Resource, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if m.current == nil {
		return nil, ErrNoStateLoaded
	}

	key := fmt.Sprintf("%s.%s", resourceType, resourceName)

	resource, ok := m.current.Resources[key]
	if !ok {
		return nil, ErrResourceNotFound(key)
	}

	return resource, nil
}

// ListResources returns all resources of a specific type.
func (m *Manager) ListResources(resourceType string) ([]*Resource, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if m.current == nil {
		return nil, ErrNoStateLoaded
	}

	resources := make([]*Resource, 0, len(m.current.Resources))

	prefix := resourceType + "."

	for key, resource := range m.current.Resources {
		if len(key) > len(prefix) && key[:len(prefix)] == prefix {
			resources = append(resources, resource)
		}
	}

	return resources, nil
}

// GetResourcesByType returns all resources of a specific type (alias for ListResources).
func (m *Manager) GetResourcesByType(resourceType string) ([]*Resource, error) {
	return m.ListResources(resourceType)
}

// UpdateResource updates an existing resource in the state.
func (m *Manager) UpdateResource(resource *Resource) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.current == nil {
		return ErrNoStateLoaded
	}

	key := resource.Type + "." + resource.Name
	if _, exists := m.current.Resources[key]; !exists {
		return ErrResourceNotFound(key)
	}

	resource.UpdatedAt = time.Now()
	m.current.Resources[key] = resource
	m.current.UpdatedAt = time.Now()

	return nil
}

// SetOutput sets an output value.
func (m *Manager) SetOutput(key string, value interface{}) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.current == nil {
		return ErrNoStateLoaded
	}

	m.current.Outputs[key] = value
	logger.Debugf("Set output %s in state", key)

	return nil
}

// GetOutput retrieves an output value.
func (m *Manager) GetOutput(key string) (interface{}, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if m.current == nil {
		return nil, ErrNoStateLoaded
	}

	value, ok := m.current.Outputs[key]
	if !ok {
		return nil, ErrOutputNotFound(key)
	}

	return value, nil
}

// AddDependency adds a dependency between resources.
func (m *Manager) AddDependency(resource, dependsOn string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.current == nil {
		return ErrNoStateLoaded
	}

	if m.current.Dependencies[resource] == nil {
		m.current.Dependencies[resource] = make([]string, 0)
	}

	// Check if dependency already exists
	for _, dep := range m.current.Dependencies[resource] {
		if dep == dependsOn {
			return nil
		}
	}

	m.current.Dependencies[resource] = append(m.current.Dependencies[resource], dependsOn)
	logger.Debugf("Added dependency %s -> %s", resource, dependsOn)

	return nil
}

// GetDependencies returns dependencies for a resource.
func (m *Manager) GetDependencies(resource string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if m.current == nil {
		return nil, ErrNoStateLoaded
	}

	deps, ok := m.current.Dependencies[resource]
	if !ok {
		return []string{}, nil
	}

	return deps, nil
}

// Lock acquires an exclusive lock on the state.
func (m *Manager) Lock(blocName string) error {
	lockPath := m.getLockPath(blocName)

	err := security.ValidatePath(lockPath)
	if err != nil {
		return fmt.Errorf("invalid lock path: %w", err)
	}

	writeguard.Check("state lock", lockPath)

	lockInfo := map[string]interface{}{
		"owner":      os.Getenv("USER"),
		"hostname":   getHostname(),
		"pid":        os.Getpid(),
		"created_at": time.Now(),
	}

	data, err := json.MarshalIndent(lockInfo, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to create lock info: %w", err)
	}

	// Atomic create-or-fail: O_CREATE|O_EXCL fails with EEXIST when the
	// lock file already exists, eliminating the stat-then-create TOCTOU
	// window of the previous implementation. Two concurrent callers can
	// no longer both observe a missing lock and both create one.
	f, err := os.OpenFile(lockPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, stateFileMode) // #nosec G304 - lockPath validated above
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return readExistingLock(lockPath)
		}

		return fmt.Errorf("failed to create lock file: %w", err)
	}

	if _, writeErr := f.Write(data); writeErr != nil {
		_ = f.Close()
		_ = os.Remove(lockPath)

		return fmt.Errorf("failed to write lock file: %w", writeErr)
	}

	closeErr := f.Close()
	if closeErr != nil {
		_ = os.Remove(lockPath)

		return fmt.Errorf("failed to close lock file: %w", closeErr)
	}

	logger.Debugf("Acquired state lock for bloc %s", blocName)

	return nil
}

// readExistingLock reads the lock file at lockPath (already validated by
// the caller) and returns the appropriate "already locked" error, with
// owner attribution when the file parses cleanly.
func readExistingLock(lockPath string) error {
	data, err := os.ReadFile(lockPath) // #nosec G304 - lockPath validated by caller
	if err != nil {
		return fmt.Errorf("failed to read lock file: %w", err)
	}

	var lockInfo map[string]interface{}
	if err := json.Unmarshal(data, &lockInfo); err == nil {
		return ErrStateIsLockedBy(lockInfo["owner"], lockInfo["created_at"])
	}

	return ErrStateIsLocked
}

// Unlock releases the lock on the state.
func (m *Manager) Unlock(blocName string) error {
	lockPath := m.getLockPath(blocName)

	writeguard.Check("state unlock", lockPath)

	err := os.Remove(lockPath)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove lock file: %w", err)
	}

	logger.Debugf("Released state lock for bloc %s", blocName)

	return nil
}

// Current returns the current state.
func (m *Manager) Current() *State {
	m.mu.RLock()
	defer m.mu.RUnlock()

	return m.current
}

// Clear clears the current state from memory.
func (m *Manager) Clear() {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.current = nil
}

// getStatePath returns the path to the state file.
func (m *Manager) getStatePath(blocName string) string {
	return filepath.Join(m.stateDir, blocName+".json")
}

// StatePath returns the file that holds the bloc's state.
func (m *Manager) StatePath(blocName string) string {
	return m.getStatePath(blocName)
}

// getLockPath returns the path to the lock file.
func (m *Manager) getLockPath(blocName string) string {
	return filepath.Join(m.stateDir, blocName+".lock")
}

// getHostname returns the hostname.
func getHostname() string {
	hostname, err := os.Hostname()
	if err != nil {
		return "unknown"
	}

	return hostname
}

// atomicStateWrite never removes the live file before its replacement is durable.
func atomicStateWrite(path string, data []byte) error {
	writeguard.Check("state write", path)

	file, err := os.CreateTemp(filepath.Dir(path), ".ocfp-state-*")
	if err != nil {
		return err
	}

	name := file.Name()
	defer func() { _ = os.Remove(name) }()

	if _, err = file.Write(data); err != nil {
		_ = file.Close()

		return err
	}

	if err = file.Sync(); err != nil {
		_ = file.Close()

		return err
	}

	if err = file.Close(); err != nil {
		return err
	}

	if err = os.Rename(name, path); err != nil {
		return err
	}

	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}

	defer func() { _ = dir.Close() }()

	return dir.Sync()
}
