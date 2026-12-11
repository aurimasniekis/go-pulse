package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-pulse/internal/secretbox"
)

func env(m map[string]string) Getenv { return func(k string) string { return m[k] } }

func keyFile(t *testing.T) string {
	p := filepath.Join(t.TempDir(), "mk")
	if err := os.WriteFile(p, []byte(secretbox.GenerateMasterKey()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestProdDefaults(t *testing.T) {
	if _, err := Load(env(map[string]string{"PULSE_MASTER_KEY_FILE": keyFile(t)})); err == nil {
		t.Fatal("prod accepted a plain-HTTP public listener")
	}
	c, err := Load(env(map[string]string{"PULSE_MASTER_KEY_FILE": keyFile(t), "PULSE_PUBLIC_ADDR": "off"}))
	if err != nil {
		t.Fatal(err)
	}
	if c.PublicAddr != "" || c.Profile != ProfileProd || c.AdminAddr != "127.0.0.1:8080" || c.MetricsAddr != "127.0.0.1:9464" || len(c.MasterKey) != 32 {
		t.Fatalf("%+v", c)
	}
}

func TestProdRefusals(t *testing.T) {
	kf := keyFile(t)
	cases := map[string]map[string]string{
		"plain http public listener":      {"PULSE_MASTER_KEY_FILE": kf},
		"cert without key":                {"PULSE_MASTER_KEY_FILE": kf, "PULSE_ORIGIN_CERT_FILE": "/x"},
		"non-loopback admin listener":     {"PULSE_MASTER_KEY_FILE": kf, "PULSE_ADMIN_ADDR": "0.0.0.0:8080"},
		"plain master key in prod":        {"PULSE_MASTER_KEY": secretbox.GenerateMasterKey()},
		"missing master key":              {},
		"removed auth mode":               tlsProd(kf, map[string]string{"PULSE_AUTH_MODE": "none"}),
		"public dashboard without a host": tlsProd(kf, map[string]string{"PULSE_ADMIN_PUBLIC": "true"}),
		"public tokens, no dashboard":     tlsProd(kf, map[string]string{"PULSE_PUBLIC_HOST": "events.example.com", "PULSE_ADMIN_PUBLIC_TOKENS": "true"}),
		"long reauth window in prod":      tlsProd(kf, map[string]string{"PULSE_REAUTH_WINDOW": "1h"}),
		"http dashboard URL in prod":      tlsProd(kf, map[string]string{"PULSE_ADMIN_URL": "http://admin.events.example.com"}),
		"dashboard URL with a path":       tlsProd(kf, map[string]string{"PULSE_ADMIN_URL": "https://admin.events.example.com/x"}),
		"unknown MFA role":                tlsProd(kf, map[string]string{"PULSE_MFA_REQUIRED_ROLES": "root"}),
		"session longer than a week":      tlsProd(kf, map[string]string{"PULSE_SESSION_MAX": "200h"}),
		"bad profile":                     {"PULSE_MASTER_KEY_FILE": kf, "PULSE_PROFILE": "staging"},
		"bad size":                        {"PULSE_MASTER_KEY_FILE": kf, "PULSE_EVENTS_MAX_BYTES": "lots"},
	}
	for name, m := range cases {
		if _, err := Load(env(m)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// tlsProd is a valid prod environment (TLS public listener with AOP) plus extra.
func tlsProd(kf string, extra map[string]string) map[string]string {
	m := map[string]string{"PULSE_MASTER_KEY_FILE": kf, "PULSE_ORIGIN_CERT_FILE": "/c", "PULSE_ORIGIN_KEY_FILE": "/k", "PULSE_AOP_CA_FILE": "/aop"}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

// The dashboard's public exposure and sign-in settings (ADR-0038).
func TestDashboardSignInSettings(t *testing.T) {
	kf := keyFile(t)
	c, err := Load(env(tlsProd(kf, map[string]string{"PULSE_PUBLIC_HOST": "events.example.com", "PULSE_ADMIN_PUBLIC": "true"})))
	if err != nil || c.AdminPublicHost != "events.example.com" || c.AdminURL != "https://events.example.com" ||
		c.ReauthWindow != 5*time.Minute || len(c.MFARequiredRoles) != 2 {
		t.Fatalf("%+v %v", c, err)
	}
	c, err = Load(env(tlsProd(kf, map[string]string{"PULSE_PUBLIC_HOST": "events.example.com", "PULSE_ADMIN_PUBLIC": "true",
		"PULSE_ADMIN_PUBLIC_HOST": "Admin.Events.Example.com", "PULSE_MFA_REQUIRED_ROLES": "none"})))
	if err != nil || c.AdminPublicHost != "admin.events.example.com" || c.AdminURL != "https://admin.events.example.com" || len(c.MFARequiredRoles) != 0 {
		t.Fatalf("%+v %v", c, err)
	}
	c, err = Load(env(tlsProd(kf, nil)))
	if err != nil || c.AdminURL != "http://127.0.0.1:8080" {
		t.Fatalf("tunnel default: %+v %v", c.AdminURL, err)
	}
}

func TestContainerAdminPublishedOnLoopback(t *testing.T) {
	c, err := Load(env(map[string]string{
		"PULSE_MASTER_KEY_FILE": keyFile(t), "PULSE_ADMIN_ADDR": "0.0.0.0:8080", "PULSE_ADMIN_PUBLISHED_LOOPBACK": "true",
		"PULSE_PUBLIC_ADDR": "off", "PULSE_ADMIN_HOSTS": "Pulse.local, x",
	}))
	if err != nil || c.AdminAddr != "0.0.0.0:8080" || len(c.AdminHosts) != 2 || c.AdminHosts[0] != "pulse.local" {
		t.Fatalf("%v %v", err, c.AdminHosts)
	}
}

func TestDevAllowsPlainKey(t *testing.T) {
	c, err := Load(env(map[string]string{"PULSE_PROFILE": "dev", "PULSE_MASTER_KEY": secretbox.GenerateMasterKey(), "PULSE_ADMIN_ADDR": "0.0.0.0:8080"}))
	if err != nil || !c.Dev() {
		t.Fatalf("%v", err)
	}
}

func TestProdPublicWithTLSAndAOP(t *testing.T) {
	c, err := Load(env(map[string]string{"PULSE_MASTER_KEY_FILE": keyFile(t), "PULSE_ORIGIN_CERT_FILE": "/c", "PULSE_ORIGIN_KEY_FILE": "/k",
		"PULSE_AOP_CA_FILE": "/aop", "PULSE_BAN_ALLOW": "203.0.113.0/24"}))
	if err != nil || c.BanThreshold != 5 || c.BanDuration != time.Hour || len(c.BanAllow) != 1 || !c.CFRefresh {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestParseBytes(t *testing.T) {
	for in, want := range map[string]int64{"1024": 1024, "10GiB": 10 << 30, "60G": 60e9, "1.5MiB": 1572864, "512 MiB": 512 << 20} {
		got, err := ParseBytes(in)
		if err != nil || got != want {
			t.Errorf("%s: %d %v", in, got, err)
		}
	}
	for _, in := range []string{"", "x", "-1", "GiB"} {
		if _, err := ParseBytes(in); err == nil || !strings.Contains(err.Error(), "invalid") {
			t.Errorf("%q accepted", in)
		}
	}
}

func TestACME(t *testing.T) {
	kf := keyFile(t)
	tok := filepath.Join(t.TempDir(), "cf")
	if err := os.WriteFile(tok, []byte("cf-dns-token\n"), 0o600); err != nil { // gitleaks:allow (test literal)
		t.Fatal(err)
	}
	base := func(kv ...string) map[string]string {
		m := map[string]string{"PULSE_MASTER_KEY_FILE": kf, "PULSE_PUBLIC_ADDR": "off", "PULSE_ACME_ENABLED": "true", "PULSE_RAW_HOST": "r.example.test"}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	c, err := Load(env(base("PULSE_ACME_CF_TOKEN_FILE", tok)))
	if err != nil {
		t.Fatal(err)
	}
	if c.ACMECFToken != "cf-dns-token" || c.ACMEDNSProvider != "cloudflare" || !strings.Contains(c.ACMEDirectory, "letsencrypt.org") {
		t.Fatalf("%+v", c)
	}
	refused := map[string]map[string]string{
		"cloudflare without token": base(),
		"plain token in prod":      base("PULSE_ACME_CF_TOKEN", "x"),
		"raw host missing":         base("PULSE_ACME_CF_TOKEN_FILE", tok, "PULSE_RAW_HOST", ""),
		"raw host localhost":       base("PULSE_ACME_CF_TOKEN_FILE", tok, "PULSE_RAW_HOST", "localhost"),
		"challtestsrv in prod":     base("PULSE_ACME_DNS_PROVIDER", "challtestsrv", "PULSE_ACME_CHALLTESTSRV_URL", "http://c:8055"),
		"challtestsrv without url": base("PULSE_PROFILE", "dev", "PULSE_ACME_DNS_PROVIDER", "challtestsrv"),
		"unknown provider":         base("PULSE_PROFILE", "dev", "PULSE_ACME_DNS_PROVIDER", "route53"),
	}
	for name, m := range refused {
		if _, err := Load(env(m)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := Load(env(base("PULSE_PROFILE", "dev", "PULSE_ACME_DNS_PROVIDER", "challtestsrv", "PULSE_ACME_CHALLTESTSRV_URL", "http://c:8055"))); err != nil {
		t.Fatalf("dev challtestsrv refused: %v", err)
	}
}

func TestNotifiers(t *testing.T) {
	kf := keyFile(t)
	tok := filepath.Join(t.TempDir(), "tg")
	if err := os.WriteFile(tok, []byte("123:abc\n"), 0o600); err != nil { // gitleaks:allow (test literal)
		t.Fatal(err)
	}
	c, err := Load(env(map[string]string{"PULSE_MASTER_KEY_FILE": kf, "PULSE_PUBLIC_ADDR": "off", "PULSE_TELEGRAM_BOT_TOKEN_FILE": tok,
		"PULSE_TELEGRAM_CHAT_ID": "-100", "PULSE_ALERT_REPEAT": "off"}))
	if err != nil {
		t.Fatal(err)
	}
	if c.TelegramToken != "123:abc" || c.AlertRepeat >= 0 || c.AlertInterval != time.Minute || c.TelegramMinSeverity != "warning" {
		t.Fatalf("%+v", c)
	}
	for name, m := range map[string]map[string]string{
		"token without chat":    {"PULSE_TELEGRAM_BOT_TOKEN_FILE": tok},
		"plain token in prod":   {"PULSE_TELEGRAM_BOT_TOKEN": "x", "PULSE_TELEGRAM_CHAT_ID": "1"},
		"bad severity":          {"PULSE_DISCORD_MIN_SEVERITY": "loud"},
		"interval too short":    {"PULSE_ALERT_INTERVAL": "1s"},
		"discord url not https": {"PULSE_DISCORD_WEBHOOK_URL_FILE": tok},
	} {
		m["PULSE_MASTER_KEY_FILE"], m["PULSE_PUBLIC_ADDR"] = kf, "off"
		if _, err := Load(env(m)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestBackups(t *testing.T) {
	kf := keyFile(t)
	dir := t.TempDir()
	ak, sk := filepath.Join(dir, "ak"), filepath.Join(dir, "sk")
	_ = os.WriteFile(ak, []byte("AKID\n"), 0o600)
	_ = os.WriteFile(sk, []byte("secret\n"), 0o600) // gitleaks:allow (test literal)
	base := func(kv ...string) map[string]string {
		m := map[string]string{"PULSE_MASTER_KEY_FILE": kf, "PULSE_PUBLIC_ADDR": "off", "PULSE_BACKUP_ENABLED": "true",
			"PULSE_BACKUP_S3_ENDPOINT": "s3.example.test", "PULSE_BACKUP_S3_BUCKET": "pulse", "PULSE_BACKUP_S3_ACCESS_KEY_FILE": ak,
			"PULSE_BACKUP_S3_SECRET_KEY_FILE": sk, "PULSE_BACKUP_AGE_RECIPIENTS": "age1example"}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	c, err := Load(env(base()))
	if err != nil {
		t.Fatal(err)
	}
	if c.BackupS3AccessKey != "AKID" || c.BackupAt != "03:30" || c.BackupKeepDaily != 7 || c.BackupS3Prefix != "pulse/" {
		t.Fatalf("%+v", c)
	}
	for name, m := range map[string]map[string]string{
		"no recipients":      base("PULSE_BACKUP_AGE_RECIPIENTS", ""),
		"no bucket":          base("PULSE_BACKUP_S3_BUCKET", ""),
		"bad time":           base("PULSE_BACKUP_AT", "25:99"),
		"insecure in prod":   base("PULSE_BACKUP_S3_INSECURE", "true"),
		"bad lookup":         base("PULSE_BACKUP_S3_LOOKUP", "magic"),
		"no daily retention": base("PULSE_BACKUP_KEEP_DAILY", "0"),
	} {
		if _, err := Load(env(m)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestStatesLimits(t *testing.T) {
	base := map[string]string{"PULSE_MASTER_KEY_FILE": keyFile(t), "PULSE_ORIGIN_CERT_FILE": "/c", "PULSE_ORIGIN_KEY_FILE": "/k", "PULSE_AOP_CA_FILE": "/aop"}
	with := func(kv ...string) map[string]string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	c, err := Load(env(with()))
	if err != nil || c.StatesMax != 4096 || c.StatesMaxWindows != 1024 || c.StatesPublic {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	// The windows default follows a small state limit.
	if c, err = Load(env(with("PULSE_STATES_MAX", "10", "PULSE_STATES_PUBLIC", "true"))); err != nil || c.StatesMax != 10 || c.StatesMaxWindows != 40 || !c.StatesPublic {
		t.Fatalf("small: %+v %v", c, err)
	}
	if c, err = Load(env(with("PULSE_STATES_MAX", "16384", "PULSE_STATES_MAX_WINDOWS", "16384"))); err != nil || c.StatesMaxWindows != 16384 {
		t.Fatalf("ceiling: %+v %v", c, err)
	}
	if c, err = Load(env(with("PULSE_STATES_MAX_WINDOWS", "0"))); err != nil || c.StatesMaxWindows != 0 {
		t.Fatalf("zero windows: %+v %v", c, err)
	}
	if c, err = Load(env(with())); err != nil || c.StatesMaxProgramBytes != 64<<20 {
		t.Fatalf("program bytes default: %d %v", c.StatesMaxProgramBytes, err)
	}
	if c, err = Load(env(with("PULSE_STATES_MAX_PROGRAM_BYTES", "256MiB"))); err != nil || c.StatesMaxProgramBytes != 256<<20 {
		t.Fatalf("program bytes: %d %v", c.StatesMaxProgramBytes, err)
	}
	for _, v := range []string{"0", "512KiB", "5GiB", "x", "-1"} {
		if _, err := Load(env(with("PULSE_STATES_MAX_PROGRAM_BYTES", v))); err == nil || !strings.Contains(err.Error(), "PULSE_STATES_MAX_PROGRAM_BYTES") {
			t.Errorf("program bytes %q accepted: %v", v, err)
		}
	}
	for _, kv := range [][]string{
		{"PULSE_STATES_MAX", "0"}, {"PULSE_STATES_MAX", "16385"}, {"PULSE_STATES_MAX", "-1"}, {"PULSE_STATES_MAX", "x"},
		{"PULSE_STATES_MAX_WINDOWS", "-1"}, {"PULSE_STATES_MAX_WINDOWS", "16385"},
		{"PULSE_STATES_MAX", "10", "PULSE_STATES_MAX_WINDOWS", "41"},
	} {
		if _, err := Load(env(with(kv...))); err == nil || !strings.Contains(err.Error(), "PULSE_STATES_MAX") {
			t.Errorf("%v accepted: %v", kv, err)
		}
	}
}

func TestMCPSettings(t *testing.T) {
	kf := keyFile(t)
	c, err := Load(env(tlsProd(kf, nil)))
	if err != nil || c.MCP || c.MCPOAuth || !c.MCPOAuthRegistration {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	c, err = Load(env(tlsProd(kf, map[string]string{"PULSE_MCP": "true", "PULSE_MCP_OAUTH": "true", "PULSE_PUBLIC_HOST": "events.example.com",
		"PULSE_MCP_OAUTH_REGISTRATION": "false"})))
	if err != nil || !c.MCP || !c.MCPOAuth || c.MCPOAuthRegistration || c.PublicURL != "https://events.example.com" {
		t.Fatalf("enabled: %+v %v", c, err)
	}
	if _, err := Load(env(map[string]string{"PULSE_MASTER_KEY_FILE": kf, "PULSE_PROFILE": "dev", "PULSE_MCP": "true", "PULSE_MCP_OAUTH": "true",
		"PULSE_PUBLIC_URL": "http://localhost:8443"})); err != nil {
		t.Fatalf("http localhost in dev: %v", err)
	}
	for name, m := range map[string]map[string]string{
		"oauth without mcp":      tlsProd(kf, map[string]string{"PULSE_MCP_OAUTH": "true", "PULSE_PUBLIC_HOST": "events.example.com"}),
		"oauth without url":      tlsProd(kf, map[string]string{"PULSE_MCP": "true", "PULSE_MCP_OAUTH": "true"}),
		"oauth with a path":      tlsProd(kf, map[string]string{"PULSE_MCP": "true", "PULSE_MCP_OAUTH": "true", "PULSE_PUBLIC_URL": "https://events.example.com/x"}),
		"oauth over plain http":  tlsProd(kf, map[string]string{"PULSE_MCP": "true", "PULSE_MCP_OAUTH": "true", "PULSE_PUBLIC_URL": "http://events.example.com"}),
		"http localhost in prod": tlsProd(kf, map[string]string{"PULSE_MCP": "true", "PULSE_MCP_OAUTH": "true", "PULSE_PUBLIC_URL": "http://localhost:8443"}),
		"mcp without listener":   {"PULSE_MASTER_KEY_FILE": kf, "PULSE_PUBLIC_ADDR": "off", "PULSE_MCP": "true"},
	} {
		if _, err := Load(env(m)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
