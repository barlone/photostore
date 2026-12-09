package config

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.ini")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoad(t *testing.T) {
	p := write(t, `
[server]
port = 9001
api_token = 0123456789abcdef;#x

[database]
dbname = photostore
user = app
password = p@ss:w/rd #1
sslmode = disable

[limits]
max_upload_mb = 1.5
`)
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Addr != "127.0.0.1:9001" || c.APIToken != "0123456789abcdef;#x" {
		t.Fatalf("server: %+v", c)
	}
	if c.StoreDir != filepath.Join(filepath.Dir(p), "store") {
		t.Fatalf("store dir = %s", c.StoreDir)
	}
	if c.MaxUploadBytes != 1572864 || c.MaxFaceSearchBytes != 256*1024 {
		t.Fatalf("limits: %d %d", c.MaxUploadBytes, c.MaxFaceSearchBytes)
	}
	u, err := url.Parse(c.DatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	pw, _ := u.User.Password()
	if u.Host != "localhost:5432" || u.Path != "/photostore" || u.User.Username() != "app" ||
		pw != "p@ss:w/rd #1" || u.Query().Get("sslmode") != "disable" {
		t.Fatalf("dsn = %s", c.DatabaseURL)
	}
}

func TestLoadErrors(t *testing.T) {
	for _, c := range []struct{ ini, want string }{
		{"[server]\napi_token = short\n[database]\ndbname=x", "api_token"},
		{"[server]\napi_token = 0123456789abcdef\n", "dbname"},
		// опечатки в числах и флагах - ошибка, а не значение по умолчанию
		{"[server]\napi_token = 0123456789abcdef\nport = 80o0\n[database]\ndbname=x", "[server] port"},
		{"[server]\napi_token = 0123456789abcdef\n[database]\ndbname=x\nport = 54e2", "[database] port"},
		{"[server]\napi_token = 0123456789abcdef\n[database]\ndbname=x\nmigrate = да", "migrate"},
		{"[server]\napi_token = 0123456789abcdef\n[database]\ndbname=x\n[limits]\nmax_upload_mb = 2O", "max_upload_mb"},
		{"[server]\napi_token = 0123456789abcdef\n[database]\ndbname=x\n[limits]\nmax_meta_kb = x", "max_meta_kb"},
	} {
		if _, err := Load(write(t, c.ini)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("ожидалась ошибка про %s, получено %v", c.want, err)
		}
	}
	if _, err := Load(filepath.Join(t.TempDir(), "missing.ini")); err == nil {
		t.Error("нет ошибки для отсутствующего файла")
	}
}

// TestFaceSearchLimit: лимит facesearch задаёт max_facesearch_kb, старый ключ max_meta_kb тоже читается,
// при обоих побеждает новый.
func TestFaceSearchLimit(t *testing.T) {
	for limits, want := range map[string]int64{
		"":                      256 * 1024,
		"max_facesearch_kb = 8": 8 * 1024,
		"max_meta_kb = 4":       4 * 1024,
		"max_meta_kb = 4\nmax_facesearch_kb = 16": 16 * 1024,
	} {
		p := write(t, "[server]\napi_token = 0123456789abcdef\n[database]\ndbname = x\nuser = y\n[limits]\n"+limits+"\n")
		c, err := Load(p)
		if err != nil {
			t.Fatal(err)
		}
		if c.MaxFaceSearchBytes != want {
			t.Fatalf("%q: %d, ожидалось %d", limits, c.MaxFaceSearchBytes, want)
		}
	}
}

// Пустое значение числового ключа - значение по умолчанию; пароль на "\" не склеивается со следующей строкой.
func TestEmptyNumbersAndBackslash(t *testing.T) {
	c, err := Load(write(t, "[server]\napi_token = 0123456789abcdef\nport =\n"+
		"[database]\ndbname = x\nuser = u\npassword = abc\\\nmax_conns = 7\n[limits]\nmax_upload_mb =\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Addr != "127.0.0.1:8000" || c.DBMaxConns != 7 || c.MaxUploadBytes != 20<<20 ||
		!strings.Contains(c.DatabaseURL, "u:abc%5C@") {
		t.Fatalf("%+v", c)
	}
}
