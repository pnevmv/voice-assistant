package platform

import (
	"bufio"
	"os"
	"strings"
)

// LoadDotEnv reads KEY=VALUE lines from path into the process environment
// without overriding variables that are already set, so a real environment
// always wins over the file. Blank lines and # comments are skipped, quotes
// around a value are removed, and a trailing " # comment" is dropped. Values are
// never logged. A missing file is reported with os.ErrNotExist so callers can
// treat it as "no file".
func LoadDotEnv(path string) error {
	f, err := os.Open(path) //nolint:gosec // path is chosen by the operator (CLI flag)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(strings.TrimPrefix(k, "export "))
		v = strings.TrimSpace(v)
		if i := strings.Index(v, " #"); i >= 0 {
			v = strings.TrimSpace(v[:i])
		}
		v = strings.Trim(v, `"'`)
		if _, set := os.LookupEnv(k); !set && v != "" {
			_ = os.Setenv(k, v)
		}
	}
	return sc.Err()
}
