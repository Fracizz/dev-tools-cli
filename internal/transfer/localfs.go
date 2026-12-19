package transfer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/Fracizz/dev-tools-cli/internal/profile"
)

// LocalFS 是本机的 devx 配置目录。
type LocalFS struct{ Root string }

func (l LocalFS) path(rel string) string { return filepath.Join(l.Root, filepath.FromSlash(rel)) }

// ReadFile 实现 FS。
func (l LocalFS) ReadFile(rel string) ([]byte, error) { return os.ReadFile(l.path(rel)) }

// WriteFile 实现 FS。
func (l LocalFS) WriteFile(rel string, data []byte) error {
	return profile.WriteFile(l.path(rel), data)
}

// Exists 实现 FS。
func (l LocalFS) Exists(p string) (bool, error) {
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil {
			return false, err
		}
		p = filepath.Join(home, p[2:])
	}
	_, err := os.Stat(p)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// MissingEnv 实现 FS。
func (l LocalFS) MissingEnv(_ context.Context, names []string) ([]string, bool) {
	var out []string
	for _, n := range names {
		if os.Getenv(n) == "" {
			out = append(out, n)
		}
	}
	return out, true
}

// Where 实现 FS。
func (l LocalFS) Where() string { return l.path("config.yaml") }
