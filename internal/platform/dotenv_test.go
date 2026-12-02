package platform_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"unipd-voice-assistant/internal/platform"
)

func TestLoadDotEnv(t *testing.T) {
	t.Setenv("DOTENV_KEEP", "from-environment")
	for _, k := range []string{"DOTENV_A", "DOTENV_QUOTED", "DOTENV_INLINE", "DOTENV_EXPORT", "DOTENV_EMPTY", "DOTENV_PARENS"} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
	path := filepath.Join(t.TempDir(), ".env")
	body := "# comment\n\nDOTENV_A=1\nDOTENV_KEEP=from-file\nDOTENV_QUOTED=\"two words\"\nDOTENV_INLINE=value   # trailing comment\n" +
		"export DOTENV_EXPORT=yes\nDOTENV_EMPTY=\nDOTENV_PARENS=\"Bot/0.1 (+contact: a@b.c)\"\nnot a line\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := platform.LoadDotEnv(path); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"DOTENV_A": "1", "DOTENV_KEEP": "from-environment", "DOTENV_QUOTED": "two words", "DOTENV_INLINE": "value",
		"DOTENV_EXPORT": "yes", "DOTENV_PARENS": "Bot/0.1 (+contact: a@b.c)"}
	for k, v := range want {
		if got := os.Getenv(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	if _, set := os.LookupEnv("DOTENV_EMPTY"); set {
		t.Error("an empty value must not be exported")
	}
	if err := platform.LoadDotEnv(filepath.Join(t.TempDir(), "missing")); !os.IsNotExist(err) {
		t.Errorf("a missing file must report os.ErrNotExist, got %v", err)
	}
}

// .env is read by `make` (include .env), `docker compose` (env_file), a shell
// (`source .env`) and LoadDotEnv. They disagree about quotes, inline comments and
// shell metacharacters, so the template must use only values all four read alike.
func TestEnvExampleIsSafeForMakeShellAndCompose(t *testing.T) {
	b, err := os.ReadFile("../../.env.example")
	if err != nil {
		t.Fatal(err)
	}
	for i, line := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.HasPrefix(strings.TrimSpace(line), "#") || k == "" {
			continue
		}
		if strings.ContainsAny(v, " \t\"'()<>;&|$`#") {
			t.Errorf(".env.example:%d %s=%q: values must not contain spaces, quotes, # or shell metacharacters (put comments on their own line)", i+1, k, v)
		}
		if strings.HasSuffix(k, " ") {
			t.Errorf(".env.example:%d: no space before '='", i+1)
		}
	}
}
