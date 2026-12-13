package config

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/goccy/go-yaml/parser"
)

// ErrInvalidSecretRef is returned for a vault reference that is not a
// path and a key joined by their last colon.
var ErrInvalidSecretRef = errors.New("invalid vault reference")

// ErrCloudflareTokenLiteral is returned when the bloc's own cloudflare
// block holds a literal api_token, which a vault path may not sit beside.
var ErrCloudflareTokenLiteral = errors.New("the bloc config holds a literal cloudflare.api_token")

// The shapes of a vault reference's path and key.
var (
	secretRefPath = regexp.MustCompile(`^[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+)*$`) //nolint:gochecknoglobals // a compiled constant
	secretRefKey  = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)                    //nolint:gochecknoglobals // a compiled constant
)

// maxSecretRefLen bounds a vault reference.
const maxSecretRefLen = 512

// SplitSecretRef splits a "path:key" vault reference on its last colon. A
// path is one or more segments of letters, digits, dots, underscores, and
// hyphens joined by slashes, and a key is one such segment.
func SplitSecretRef(ref string) (string, string, error) {
	i := strings.LastIndex(ref, ":")
	if len(ref) > maxSecretRefLen || i <= 0 || !secretRefPath.MatchString(ref[:i]) || !secretRefKey.MatchString(ref[i+1:]) {
		return "", "", fmt.Errorf("%w %q: want a vault path and a key joined by a colon, such as secret/bloc/cloudflare:api_token", ErrInvalidSecretRef, shortBase(ref))
	}

	return ref[:i], ref[i+1:], nil
}

// SetCloudflareTokenVaultPath records ref as cloudflare.api_token_vault_path
// of cfg's bloc in the file cfg was loaded from, and in cfg itself. The
// bloc is either an entry of the file's blocs: map or the whole of a flat
// file. It refuses a bloc whose own cloudflare block holds a literal
// api_token, and no refusal quotes that token. The rewrite keeps the
// file's comments and every other key, and it leaves the file alone when
// it already names ref.
func SetCloudflareTokenVaultPath(cfg *Config, ref string) error {
	_, _, err := SplitSecretRef(ref)
	if err != nil {
		return err
	}

	if cfg.SourcePath == "" {
		return ErrNoSourcePath
	}

	data, err := os.ReadFile(cfg.SourcePath)
	if err != nil {
		return fmt.Errorf("read %s: %w", cfg.SourcePath, err)
	}

	file, err := parser.ParseBytes(data, parser.ParseComments)
	if err != nil {
		return fmt.Errorf("parse %s: %w", cfg.SourcePath, err)
	}

	root, err := blocYAMLPath(file, cfg.Name, cfg.SourcePath)
	if err != nil {
		return err
	}

	literal, err := yamlPathExists(file, root+".cloudflare.api_token")
	if err != nil {
		return err
	}

	if literal {
		return fmt.Errorf("%w in %s for bloc %s, and a vault path cannot sit beside it", ErrCloudflareTokenLiteral, cfg.SourcePath, cfg.Name)
	}

	block, err := yamlPathExists(file, root+".cloudflare")
	if err != nil {
		return err
	}

	src := strconv.Quote(ref)
	changed := true

	if block {
		changed, err = setEntryKey(file, root+".cloudflare", "api_token_vault_path", src)
	} else {
		err = mergeAt(file, root, "cloudflare:\n  api_token_vault_path: "+src)
	}

	if err != nil {
		return err
	}

	if changed {
		err = writeFileAtomic(cfg.SourcePath, []byte(file.String()+"\n"))
		if err != nil {
			return err
		}

		dropCachedConfigs(cfg.SourcePath)
	}

	if cfg.Cloudflare == nil {
		cfg.Cloudflare = &CloudflareConfig{} //nolint:exhaustruct // only the token path is known
	}

	cfg.Cloudflare.APITokenVaultPath = ref

	return nil
}
