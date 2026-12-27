package postgres

import (
	"cmp"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	mink "go-mink.dev"
)

// Only settings that have an unambiguous libpq environment equivalent can
// be forwarded. Ignoring an unknown option could change the connection.
var toolSettings = map[string]string{
	"sslmode": "PGSSLMODE", "sslrootcert": "PGSSLROOTCERT",
	"sslcert": "PGSSLCERT", "sslkey": "PGSSLKEY",
	"connect_timeout": "PGCONNECT_TIMEOUT", "application_name": "PGAPPNAME",
	"channel_binding": "PGCHANNELBINDING", "target_session_attrs": "PGTARGETSESSIONATTRS",
	"options": "PGOPTIONS",
}

// A client receives database credentials. Never select one from the current
// directory or the caller's search path. An explicit installation is exclusive.
func clientPath(name string) (string, error) {
	dirs := []string{"/usr/bin", "/usr/local/bin", "/opt/homebrew/bin"}
	if runtime.GOOS == "windows" {
		name += ".exe"
		dirs = nil // PostgreSQL uses version-specific installation directories.
	}
	if dir := os.Getenv("MINK_POSTGRES_BIN"); dir != "" {
		if !filepath.IsAbs(dir) {
			return "", fmt.Errorf("%w: MINK_POSTGRES_BIN must be absolute", mink.ErrInvalidQuery)
		}
		dirs = []string{dir}
	}
	for _, dir := range dirs {
		path := filepath.Join(dir, name)
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		parent, err := os.Stat(dir)
		if err != nil {
			return "", err
		}
		if !info.Mode().IsRegular() || (runtime.GOOS != "windows" && (parent.Mode()|info.Mode())&0o002 != 0) {
			return "", fmt.Errorf("mink/postgres: unsafe client installation for %s: %w", name, os.ErrPermission)
		}
		return path, nil
	}
	return "", fmt.Errorf("mink/postgres: %s not found, set MINK_POSTGRES_BIN to its installation directory: %w", name, exec.ErrNotFound)
}

func connectionEnvironment(databaseURL string) ([]string, string, error) {
	u, err := url.Parse(databaseURL)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") ||
		u.Fragment != "" || u.Hostname() == "" || strings.Contains(u.Hostname(), ",") ||
		!catalogName(strings.TrimPrefix(u.Path, "/")) || strings.ContainsAny(u.User.Username(), "\x00\r\n") {
		return nil, "", fmt.Errorf("%w: expected a single-host PostgreSQL URL with a database name", mink.ErrInvalidQuery)
	}
	port := cmp.Or(u.Port(), os.Getenv("PGPORT"), "5432")
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return nil, "", fmt.Errorf("%w: invalid PostgreSQL port", mink.ErrInvalidQuery)
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, "", fmt.Errorf("%w: malformed PostgreSQL connection options", mink.ErrInvalidQuery)
	}
	env := []string{"PGHOST=" + u.Hostname(), "PGPORT=" + port, "PGDATABASE=" + strings.TrimPrefix(u.Path, "/")}
	if user := cmp.Or(u.User.Username(), os.Getenv("PGUSER")); user != "" {
		env = append(env, "PGUSER="+user)
	}
	env, err = appendClientOptions(env, query)
	password, _ := u.User.Password()
	return env, password, err
}

func appendClientOptions(env []string, query url.Values) ([]string, error) {
	for key, values := range query {
		name, ok := toolSettings[key]
		if !ok || len(values) != 1 || values[0] == "" || strings.ContainsRune(values[0], 0) {
			return nil, fmt.Errorf("%w: unsupported, empty or repeated PostgreSQL connection option", mink.ErrInvalidQuery)
		}
		env = append(env, name+"="+values[0])
	}
	// Inherit client runtime paths and libpq defaults, never application
	// secrets or a service/host override that can redirect the connection.
	if runtime.GOOS != "windows" {
		env = append(env, "PATH=/usr/bin:/bin")
	}
	for _, key := range []string{"SystemRoot", "WINDIR", "TEMP", "TMP", "TMPDIR", "HOME", "USERPROFILE", "APPDATA", "LANG"} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	for option, key := range toolSettings {
		if value, ok := os.LookupEnv(key); ok && !query.Has(option) {
			env = append(env, key+"="+value)
		}
	}
	return env, nil
}

func toolEnvironment(databaseURL string) ([]string, func() error, error) {
	env, password, err := connectionEnvironment(databaseURL)
	if err != nil {
		return nil, nil, err
	}
	if password == "" {
		if file := os.Getenv("PGPASSFILE"); file != "" {
			env = append(env, "PGPASSFILE="+file)
		}
		return env, func() error { return nil }, nil
	}
	path, err := pgPasswordFile(password)
	if err != nil {
		return nil, nil, err
	}
	return append(env, "PGPASSFILE="+path), func() error {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("mink/postgres: remove password file: %w", err)
		}
		return nil
	}, nil
}

func pgPasswordFile(password string) (string, error) {
	if strings.ContainsAny(password, "\x00\r\n") {
		return "", fmt.Errorf("%w: unsupported character in PostgreSQL password", mink.ErrInvalidQuery)
	}
	f, err := os.CreateTemp("", ".mink-pgpass-*")
	if err != nil {
		return "", fmt.Errorf("mink/postgres: create password file: %w", err)
	}
	// A restrictive umask can remove owner read access. The client must
	// reopen this file after we close it. Windows uses the directory ACL.
	if runtime.GOOS != "windows" {
		err = f.Chmod(0o600)
	}
	if err == nil {
		escaped := strings.NewReplacer("\\", "\\\\", ":", "\\:").Replace(password)
		_, err = f.WriteString("*:*:*:*:" + escaped + "\n")
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", fmt.Errorf("mink/postgres: write password file: %w", err)
	}
	return f.Name(), nil
}
