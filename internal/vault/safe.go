package vault

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
	"go.uber.org/zap"

	"github.com/hashicorp/vault/api"
)

// Safe provides operations compatible with the Genesis 'safe' CLI tool
// but uses the HashiCorp Vault API directly.
type Safe struct {
	client *Client
	engine *EngineDetector
	logger *zap.SugaredLogger
}

// NewSafe creates a new Safe wrapper around a vault client.
func NewSafe(client *Client) *Safe {
	return &Safe{
		client: client,
		engine: NewEngineDetector(client),
		logger: logger.Get(),
	}
}

// Set stores a key-value pair at the specified path, merging it into the keys
// already there. This mimics the behavior of 'safe set path key=value'. It
// fails without writing when the existing record cannot be read.
func (s *Safe) Set(path, key string, value interface{}) error {
	// Ensure path doesn't start with /
	path = strings.TrimPrefix(path, "/")

	s.logger.Debugw("Setting vault secret", "path", path, "key", key)

	// Determine if we're using KV v1 or v2
	isKVv2, err := s.engine.IsKVv2(path)
	if err != nil {
		s.logger.Warnw("Failed to detect engine type, assuming KV v1", "path", path, "error", err)

		isKVv2 = false
	}

	// Determine read path based on engine version
	readPath := path
	if isKVv2 {
		readPath = s.convertToKVv2WritePath(path)
	}

	// Read existing data first to preserve other keys
	existingData := make(map[string]interface{})

	// A missing record comes back as a nil secret with no error, and starts
	// empty. Any read error is returned without writing, because writing now
	// would replace the record with only this key and drop the rest.
	secret, err := s.client.logical.Read(readPath)
	if err != nil {
		return fmt.Errorf("failed to read existing secrets at %s before merging: %w", path, err)
	}

	if secret != nil && secret.Data != nil {
		// Handle both KV v1 and v2 formats
		if data, ok := secret.Data["data"].(map[string]interface{}); ok {
			// KV v2 format
			existingData = data
		} else {
			// KV v1 format
			existingData = secret.Data
		}
	}

	// Update with new key-value
	existingData[key] = value

	// Determine write path and data format based on engine version
	var writePath string

	var writeData map[string]interface{}

	if isKVv2 {
		// KV v2: convert path and wrap data
		writePath = s.convertToKVv2WritePath(path)
		writeData = map[string]interface{}{
			"data": existingData,
		}
	} else {
		// KV v1: use path and data directly
		writePath = path
		writeData = existingData
	}

	// Write the updated data with retry
	err = RetryableVaultOperation("set", path, key, func() error {
		_, writeErr := s.client.logical.Write(writePath, writeData)
		if writeErr != nil {
			return fmt.Errorf("vault write operation failed: %w", writeErr)
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to write secret to %s: %w", path, err)
	}

	s.logger.Debugw("Successfully set vault secret", "path", path, "key", key)

	return nil
}

// SetMultiple stores multiple key-value pairs at the specified path, merging
// them into the keys already there. This is more efficient than calling Set
// multiple times. It fails without writing when the existing record cannot be
// read.
func (s *Safe) SetMultiple(path string, data map[string]interface{}) error { //nolint:funlen // KV v2 support requires additional logic
	// Ensure path doesn't start with /
	path = strings.TrimPrefix(path, "/")

	s.logger.Debugw("Setting multiple vault secrets", "path", path, "keys", len(data))

	// Determine if we're using KV v1 or v2
	isKVv2, err := s.engine.IsKVv2(path)
	if err != nil {
		s.logger.Warnw("Failed to detect engine type, assuming KV v1", "path", path, "error", err)

		isKVv2 = false
	}

	// Determine read path based on engine version
	readPath := path
	if isKVv2 {
		readPath = s.convertToKVv2WritePath(path)
	}

	// Read existing data first to preserve other keys
	existingData := make(map[string]interface{})

	// A missing record comes back as a nil secret with no error, and starts
	// empty. Any read error is returned without writing, because writing now
	// would replace the record with only the keys sent and drop the rest.
	secret, err := s.client.logical.Read(readPath)
	if err != nil {
		return fmt.Errorf("failed to read existing secrets at %s before merging: %w", path, err)
	}

	if secret != nil && secret.Data != nil {
		// Handle both KV v1 and v2 formats
		if secretData, ok := secret.Data["data"].(map[string]interface{}); ok {
			// KV v2 format
			existingData = secretData
		} else {
			// KV v1 format
			existingData = secret.Data
		}
	}

	// Merge with new data
	for key, value := range data {
		existingData[key] = value
	}

	// Determine write path and data format based on engine version
	var writePath string

	var writeData map[string]interface{}

	if isKVv2 {
		// KV v2: convert path and wrap data
		writePath = s.convertToKVv2WritePath(path)
		writeData = map[string]interface{}{
			"data": existingData,
		}
	} else {
		// KV v1: use path and data directly
		writePath = path
		writeData = existingData
	}

	// Write the updated data with retry
	err = RetryableVaultOperation("set_multiple", path, "", func() error {
		_, writeErr := s.client.logical.Write(writePath, writeData)
		if writeErr != nil {
			return fmt.Errorf("vault write operation failed: %w", writeErr)
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to write secrets to %s: %w", path, err)
	}

	s.logger.Debugw("Successfully set multiple vault secrets", "path", path, "keys", len(data))

	return nil
}

// Get retrieves a value for a specific key at the given path
// This mimics the behavior of 'safe get path:key'.
func (s *Safe) Get(path, key string) (interface{}, error) {
	// Ensure path doesn't start with /
	path = strings.TrimPrefix(path, "/")

	s.logger.Debugw("Getting vault secret", "path", path, "key", key)

	// Determine read path based on engine version
	isKVv2, err := s.engine.IsKVv2(path)
	if err != nil {
		s.logger.Warnw("Failed to detect engine type for read, assuming KV v1", "path", path, "error", err)

		isKVv2 = false
	}

	readPath := path
	if isKVv2 {
		// KV v2: convert path for read
		readPath = s.convertToKVv2WritePath(path)
	}

	var secret *api.Secret

	err = RetryableVaultOperation("get", path, key, func() error {
		var readErr error

		secret, readErr = s.client.logical.Read(readPath)
		if readErr != nil {
			return fmt.Errorf("vault read operation failed: %w", readErr)
		}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to read secret from %s: %w", path, err)
	}

	if secret == nil || secret.Data == nil {
		return nil, ErrNoSecretFoundAtPath(path)
	}

	// Handle both KV v1 and v2 formats
	var data map[string]interface{}
	if secretData, ok := secret.Data["data"].(map[string]interface{}); ok {
		// KV v2 format
		data = secretData
	} else {
		// KV v1 format
		data = secret.Data
	}

	if key == "" {
		// Return all data if no specific key requested
		return data, nil
	}

	value, exists := data[key]
	if !exists {
		return nil, ErrKeyNotFoundAtPath(key, path)
	}

	s.logger.Debugw("Successfully retrieved vault secret", "path", path, "key", key)

	return value, nil
}

// GetAll retrieves all key-value pairs at the given path
// This mimics the behavior of 'safe get path'.
func (s *Safe) GetAll(path string) (map[string]interface{}, error) {
	result, err := s.Get(path, "")
	if err != nil {
		return nil, err
	}

	data, ok := result.(map[string]interface{})
	if !ok {
		return nil, ErrUnexpectedDataTypeAtPath(path)
	}

	return data, nil
}

// Exists checks if a path exists in vault.
func (s *Safe) Exists(path string) (bool, error) {
	// Ensure path doesn't start with /
	path = strings.TrimPrefix(path, "/")

	secret, err := s.client.logical.Read(path)
	if err != nil {
		// If we get a permission denied or similar, the path might exist
		// but we can't read it. For now, treat any error as "doesn't exist"
		s.logger.Debugw("Error checking path existence", "path", path, "error", err)

		return false, nil
	}

	return secret != nil, nil
}

// Delete removes a specific key from a path, or the entire path if no key specified.
func (s *Safe) Delete(path, key string) error {
	// Ensure path doesn't start with /
	path = strings.TrimPrefix(path, "/")

	if key == "" {
		// Delete entire path
		s.logger.Debugw("Deleting entire vault path", "path", path)

		_, err := s.client.logical.Delete(path)
		if err != nil {
			return fmt.Errorf("failed to delete path %s: %w", path, err)
		}

		return nil
	}

	// Delete specific key - need to read, modify, and write back
	s.logger.Debugw("Deleting vault secret key", "path", path, "key", key)

	data, err := s.GetAll(path)
	if err != nil {
		return fmt.Errorf("failed to read path before deletion: %w", err)
	}

	delete(data, key)

	// Write back the modified data
	return s.SetMultiple(path, data)
}

// List returns all paths under the given path, and none when it holds
// nothing. A path whose engine cannot be found is an error. Read as KV v1,
// a KV v2 mount answers that it holds nothing, which a caller would take
// for the truth.
func (s *Safe) List(path string) ([]string, error) {
	// Ensure path doesn't start with / but ends with /
	path = strings.TrimPrefix(path, "/")
	if !strings.HasSuffix(path, "/") {
		path += "/"
	}

	s.logger.Infow("Listing vault paths", "path", path)

	// Determine list path based on engine version
	isKVv2, err := s.engine.IsKVv2(path)
	if err != nil {
		return nil, fmt.Errorf("find the engine that holds %s: %w", path, err)
	}

	listPath := path
	if isKVv2 {
		// KV v2: convert path for list (use metadata)
		listPath = s.convertToKVv2ListPath(path)
		s.logger.Infow("Using KV v2 - converted to metadata path", "logical", path, "api", listPath)
	} else {
		s.logger.Infow("Using KV v1 - no path conversion", "path", path)
	}

	secret, err := s.client.logical.List(listPath)
	if err != nil {
		return nil, fmt.Errorf("failed to list paths under %s: %w", path, err)
	}

	if secret == nil || secret.Data == nil {
		return []string{}, nil
	}

	keys, ok := secret.Data["keys"].([]interface{})
	if !ok {
		return []string{}, nil
	}

	paths := make([]string, 0, len(keys))
	for _, key := range keys {
		if keyStr, ok := key.(string); ok {
			paths = append(paths, keyStr)
		}
	}

	s.logger.Debugw("Successfully listed vault paths", "path", path, "count", len(paths))

	return paths, nil
}

// Export exports all secrets from a path recursively.
func (s *Safe) Export(path string) (map[string]interface{}, error) {
	// Ensure path doesn't start with /
	path = strings.TrimPrefix(path, "/")

	s.logger.Infow("Starting export from vault", "path", path)

	result := make(map[string]interface{})

	err := s.exportRecursive(path, "", result)
	if err != nil {
		s.logger.Errorw("Export failed", "path", path, "error", err)

		return nil, fmt.Errorf("failed to export from %s: %w", path, err)
	}

	s.logger.Infow("Successfully exported vault secrets", "path", path, "total_entries", len(result))

	return result, nil
}

// Import imports secrets to a path.
func (s *Safe) Import(path string, data map[string]interface{}) error {
	// Ensure path doesn't start with /
	path = strings.TrimPrefix(path, "/")

	s.logger.Debugw("Importing vault secrets", "path", path, "entries", len(data))

	for subPath, value := range data {
		fullPath := path
		if subPath != "" {
			fullPath = filepath.Join(path, subPath)
		}

		if valueMap, ok := value.(map[string]interface{}); ok {
			// This is a nested structure, import as multiple keys
			err := s.SetMultiple(fullPath, valueMap)
			if err != nil {
				return fmt.Errorf("failed to import to %s: %w", fullPath, err)
			}
		} else {
			// This is a single value, import as a single key
			err := s.Set(fullPath, "value", value)
			if err != nil {
				return fmt.Errorf("failed to import single value to %s: %w", fullPath, err)
			}
		}
	}

	s.logger.Debugw("Successfully imported vault secrets", "path", path, "entries", len(data))

	return nil
}

// GetEngineInfo returns engine information for a path.
func (s *Safe) GetEngineInfo(path string) (*EngineInfo, error) {
	return s.engine.DetectEngineForPath(path)
}

// MustGet is like Get but panics on error (for compatibility with Genesis patterns).
func (s *Safe) MustGet(path, key string) interface{} {
	value, err := s.Get(path, key)
	if err != nil {
		panic(fmt.Sprintf("failed to get %s:%s - %v", path, key, err))
	}

	return value
}

// GetString is a convenience method to get a string value.
func (s *Safe) GetString(path, key string) (string, error) {
	value, err := s.Get(path, key)
	if err != nil {
		return "", err
	}

	if str, ok := value.(string); ok {
		return str, nil
	}

	return "", ErrValueNotStringAtPath(path, key)
}

// GetJSON gets a value and returns it as JSON.
func (s *Safe) GetJSON(path, key string) ([]byte, error) {
	value, err := s.Get(path, key)
	if err != nil {
		return nil, err
	}

	data, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal value: %w", err)
	}

	return data, nil
}

// convertToKVv2WritePath converts a logical path to the API write path for KV v2
// For KV v2, writes go to mount/data/path instead of mount/path.
func (s *Safe) convertToKVv2WritePath(logicalPath string) string {
	const minPartsForSubpath = 2

	// Split path into mount and rest
	parts := strings.SplitN(logicalPath, "/", minPartsForSubpath)
	if len(parts) < minPartsForSubpath {
		// Path has no subpath, just add /data
		return logicalPath + "/data"
	}

	mount := parts[0]
	rest := parts[1]

	// Insert /data/ after mount
	return mount + "/data/" + rest
}

// convertToKVv2ListPath converts a logical path to the API list path for KV v2
// For KV v2, list operations go to mount/metadata/path instead of mount/path.
func (s *Safe) convertToKVv2ListPath(logicalPath string) string {
	const minPartsForSubpath = 2

	// Ensure path ends with / for list operations
	if !strings.HasSuffix(logicalPath, "/") {
		logicalPath += "/"
	}

	// Split path into mount and rest
	parts := strings.SplitN(logicalPath, "/", minPartsForSubpath)
	if len(parts) < minPartsForSubpath {
		// Path has no subpath, just add /metadata/
		return strings.TrimSuffix(logicalPath, "/") + "/metadata/"
	}

	mount := parts[0]
	rest := parts[1]

	// Insert /metadata/ after mount
	return mount + "/metadata/" + rest
}

// exportRecursive recursively exports secrets from a path.
func (s *Safe) exportRecursive(basePath, currentPath string, result map[string]interface{}) error {
	fullPath := basePath
	if currentPath != "" {
		fullPath = filepath.Join(basePath, currentPath)
	}

	s.logger.Debugw("exportRecursive processing", "basePath", basePath, "currentPath", currentPath, "fullPath", fullPath)

	// Try to read as a secret first
	data, err := s.GetAll(fullPath)
	secretFound := (err == nil)

	if secretFound {
		// This is a secret, store it
		s.logger.Debugw("Found secret at path", "fullPath", fullPath, "keys", len(data))

		if currentPath == "" {
			// Root level
			for k, v := range data {
				result[k] = v
			}
		} else {
			result[currentPath] = data
		}
		// DON'T return yet - this path might ALSO have subdirectories
	} else {
		s.logger.Debugw("Not a secret, trying to list as directory", "fullPath", fullPath, "getError", err)
	}

	// Try to list as a directory (even if we found a secret above)
	// In Vault, a path can contain BOTH keys AND subdirectories
	paths, listErr := s.List(fullPath)
	if listErr != nil {
		// Failed to list as directory
		if secretFound {
			// We got the secret data, so this is not an error - just no subdirectories
			s.logger.Debugw("Path has secret but no subdirectories", "fullPath", fullPath)

			return nil
		}
		// Neither a secret nor a directory we can list
		s.logger.Errorw("Failed to list directory", "fullPath", fullPath, "error", listErr)

		return listErr
	}

	s.logger.Infow("Listed directory", "fullPath", fullPath, "subpaths", len(paths), "also_has_secret", secretFound)

	// Process each sub-path
	for _, subPath := range paths {
		var newCurrentPath string
		if currentPath == "" {
			newCurrentPath = strings.TrimSuffix(subPath, "/")
		} else {
			newCurrentPath = filepath.Join(currentPath, strings.TrimSuffix(subPath, "/"))
		}

		s.logger.Debugw("Recursing into subpath", "subPath", subPath, "newCurrentPath", newCurrentPath)

		err := s.exportRecursive(basePath, newCurrentPath, result)
		if err != nil {
			return err
		}
	}

	s.logger.Debugw("Finished processing path", "fullPath", fullPath, "total_results", len(result))

	return nil
}
