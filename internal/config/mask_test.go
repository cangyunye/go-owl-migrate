package config

import "testing"

func TestMaskDSN(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"postgres url", "postgres://scott:tiger@db.example:5432/app", "postgres://scott:******@db.example:5432/app"},
		{"oracle url", "oracle://scott:tiger@10.0.0.1:1521/ORCL", "oracle://scott:******@10.0.0.1:1521/ORCL"},
		{"mysql native", "scott:tiger@tcp(127.0.0.1:3306)/app", "scott:******@tcp(127.0.0.1:3306)/app"},
		{"mysql native, password with slash", "scott:my/pass@tcp(127.0.0.1:3306)/app", "scott:******@tcp(127.0.0.1:3306)/app"},
		{"url without password", "postgres://scott@db.example:5432/app", "postgres://scott@db.example:5432/app"},
		{"pg-kv", "host=127.0.0.1 port=5432 user=postgres password=secret dbname=mydb sslmode=disable",
			"host=127.0.0.1 port=5432 user=postgres password=****** dbname=mydb sslmode=disable"},
		{"pg-kv quoted", `host=db password="s3cr3t pass" dbname=app`, `host=db password="******" dbname=app`},
		{"pg-kv pwd key", "host=db pwd=plain dbname=app", "host=db pwd=****** dbname=app"},
		{"pg-kv Password key", "host=db Password=topsecret dbname=app", "host=db Password=****** dbname=app"},
		{"pg-kv password at end", "host=db user=app password=tail", "host=db user=app password=******"},
		{"kv semicolon", "host=db;port=5432;password=secret;dbname=app", "host=db;port=5432;password=******;dbname=app"},
		{"kv no password", "host=db;port=5432;dbname=app", "host=db;port=5432;dbname=app"},
		{"kv adjacent key not matched", "host=db;sslpassword=x;port=1", "host=db;sslpassword=x;port=1"},
		{"url query with @ in params", "postgres://scott:tiger@db.example:5432/app?email=a@b.com", "postgres://scott:******@db.example:5432/app?email=a@b.com"},
		{"empty", "", ""},
		{"unrecognized", "some-host:1521", "some-host:1521"},
		{"unrecognized with password-ish token", "totally opaque string", "totally opaque string"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := MaskDSN(tc.in); got != tc.want {
				t.Errorf("MaskDSN(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestReplaceDSNPassword: the plan protocol swaps a profile DSN's password
// for a sentinel — the swap must hit both recognized DSN shapes and never
// corrupt unrecognized ones.
func TestReplaceDSNPassword(t *testing.T) {
	cases := []struct {
		name, dsn, repl, want string
	}{
		{"url-form", "oracle://scott:tiger@127.0.0.1:1521/XEPDB1", "__PWD_oracle__", "oracle://scott:__PWD_oracle__@127.0.0.1:1521/XEPDB1"},
		{"mysql-native", "root:root123456@tcp(127.0.0.1:3306)/shop", "__PWD_mysql__", "root:__PWD_mysql__@tcp(127.0.0.1:3306)/shop"},
		{"pg-kv", "host=127.0.0.1 port=5432 user=postgres password=secret dbname=mydb", "__PWD_pg__",
			"host=127.0.0.1 port=5432 user=postgres password=__PWD_pg__ dbname=mydb"},
		{"kv", "host=db;port=5432;password=secret;dbname=app", "__PWD_kv__",
			"host=db;port=5432;password=__PWD_kv__;dbname=app"},
		{"pg-kv quoted", `host=db password='p@ss word' dbname=app`, "__PWD_q__",
			`host=db password='__PWD_q__' dbname=app`},
	}
	for _, c := range cases {
		if got := ReplaceDSNPassword(c.dsn, c.repl); got != c.want {
			t.Errorf("%s: ReplaceDSNPassword(%q) = %q, want %q", c.name, c.dsn, got, c.want)
		}
	}
	// Unrecognized shape must be returned unchanged (fail-closed handled by callers).
	opaque := "some opaque dsn string"
	if got := ReplaceDSNPassword(opaque, "__PWD_x__"); got != opaque {
		t.Errorf("opaque DSN must be unchanged, got %q", got)
	}
	if got := ReplaceDSNPassword("", "x"); got != "" {
		t.Errorf("empty DSN = %q", got)
	}
}
