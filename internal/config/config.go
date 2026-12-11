// Package config loads pulsed configuration from PULSE_* environment variables, with *_FILE variants for secrets
// (PL-OPS-003/004). docs/operator/configuration.md documents every variable and is the contract with deployments.
package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aurimasniekis/go-pulse/internal/bootstrap"
	"github.com/aurimasniekis/go-pulse/internal/secretbox"
)

// Profiles.
const (
	ProfileDev  = "dev"
	ProfileProd = "prod"
)

// Config is the full pulsed configuration.
type Config struct {
	Profile  string
	LogLevel string
	Layout   bootstrap.Layout

	MasterKey []byte

	// NATS
	NATSURL             string // pulsed's own connection, e.g. tls://nats:4222
	NATSTLSName         string // server name verified on the NATS TLS cert (ADR-0023)
	NATSClientListen    string // rendered into nats.conf by init
	NATSMonitorListen   string
	NATSWebsocketListen string
	NATSWebsocketURL    string // where pulsed proxies /ws to
	NATSMaxFileStore    int64
	RawHost             string // r.events.example.com
	PublicNATSURL       string // what tools use, shown in snippets
	PublicURL           string // public HTTPS base URL, shown in snippets
	PublicHost          string // events.example.com
	EventsMaxBytes      int64

	// Listeners
	PublicAddr             string
	AdminAddr              string
	MetricsAddr            string
	AdminPublishedLoopback bool     // compose publishes the admin port only on host loopback (ADR-0008)
	AdminHosts             []string // extra Host names accepted by the admin listener (DNS-rebinding guard)
	// Dashboard sign-in (ADR-0038)
	AdminPublic      bool          // also serve the dashboard on the public listener
	AdminPublicHost  string        // its hostname there (default PULSE_PUBLIC_HOST: same host, path routing)
	AdminPublicPATs  bool          // accept network-restricted personal access tokens there (automation)
	AdminURL         string        // the dashboard origin SSO redirects to and links point at
	SessionIdle      time.Duration // sign-out after inactivity
	SessionMax       time.Duration // absolute session lifetime
	ReauthWindow     time.Duration // sensitive actions need authentication this recent
	MFARequiredRoles []string      // password accounts with these roles must enroll TOTP
	removedAuthMode  string        // PULSE_AUTH_MODE is refused (ADR-0038)
	OutboundAllow    []string      // networks outbound webhooks may reach despite the SSRF guard
	AOPCAFile        string        // client CA for Authenticated Origin Pulls on the public listener
	BanThreshold     int
	BanWindow        time.Duration
	BanDuration      time.Duration
	BanMax           time.Duration
	BanAllow         []string // never-ban networks (operator allowlist from config)
	HostIPs          []string // the host's own addresses, never banned
	CFRefresh        bool     // refresh Cloudflare ranges daily from the API
	CFAccountID      string   // Cloudflare IP list sync (optional)
	CFBanListID      string
	CFBanListToken   string
	OriginCertFile   string // public listener TLS certificate (Cloudflare Origin CA), PEM
	OriginKeyFile    string

	// ACME for the raw NATS hostname (PL-EDGE-006)
	ACMEEnabled      bool
	ACMEDirectory    string
	ACMEEmail        string
	ACMEDNSProvider  string // cloudflare | challtestsrv (dev/tests)
	ACMECFToken      string
	ACMEChallTestSrv string   // challtestsrv management URL
	ACMEDNSResolvers []string // resolvers lego uses for its own checks
	ACMECAFile       string   // extra roots for the ACME directory's TLS (pebble)
	ACMENATSAddr     string   // host:port to verify the served certificate on (default: from PULSE_NATS_URL)

	// Alerts and notifiers (PL-OBS-004..006)
	AlertInterval       time.Duration
	AlertRepeat         time.Duration // < 0 disables reminders
	TelegramToken       string
	TelegramChatID      string
	TelegramAPIURL      string
	TelegramMinSeverity string
	DiscordWebhookURL   string
	DiscordMinSeverity  string

	// Backups (PL-BAK-001..009)
	BackupEnabled        bool
	BackupAt             string // HH:MM UTC
	BackupKeepDaily      int
	BackupKeepWeekly     int
	BackupKeepMonthly    int
	BackupAgeRecipients  string
	BackupS3Endpoint     string
	BackupS3Bucket       string
	BackupS3Prefix       string
	BackupS3Region       string
	BackupS3Lookup       string // auto | path | virtual
	BackupS3Insecure     bool
	BackupS3CAFile       string
	BackupS3CreateBucket bool
	BackupS3AccessKey    string
	BackupS3SecretKey    string

	// States (ADR-0043)
	// MCP (ADR-0049)
	MCP                  bool // PULSE_MCP: serve the MCP endpoint on the public listener (HTTP tokens)
	MCPOAuth             bool // PULSE_MCP_OAUTH: let remote apps connect with OAuth (needs an https PULSE_PUBLIC_URL)
	MCPOAuthRegistration bool // PULSE_MCP_OAUTH_REGISTRATION: dynamic client registration (default on with OAuth)

	StatesPublic     bool // PULSE_STATES_PUBLIC: allow public states (served without a token)
	StatesMax        int  // PULSE_STATES_MAX: states in total (1 … 16384, default 4096)
	StatesMaxWindows int  // PULSE_STATES_MAX_WINDOWS: windows in total (0 … 4 × StatesMax, at most 16384, default min(1024, 4 × StatesMax))
	// StatesMaxProgramBytes is PULSE_STATES_MAX_PROGRAM_BYTES: budget for the estimated size of all compiled state
	// expressions (1MiB … 4GiB, default 64MiB).
	StatesMaxProgramBytes int64

	ShutdownTimeout time.Duration
}

// States limits (docs/design/states.md §5.5).
const (
	StatesMaxDefault        = 4096
	StatesMaxCeiling        = 16384
	StatesMaxWindowsDefault = 1024
	StatesWindowsPerState   = 4

	StatesMaxProgramBytesDefault = 64 << 20
	StatesMaxProgramBytesMin     = 1 << 20
	StatesMaxProgramBytesMax     = 4 << 30
)

// Getenv abstracts os.Getenv for tests.
type Getenv func(string) string

// Load reads the configuration from the environment.
func Load(getenv Getenv) (*Config, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	e := envReader{get: getenv}
	c := &Config{
		Profile:  e.str("PULSE_PROFILE", ProfileProd),
		LogLevel: e.str("PULSE_LOG_LEVEL", "info"),
		Layout: bootstrap.Layout{
			DataDir: e.str("PULSE_DATA_DIR", "/data/pulsed"),
			NATSDir: e.str("PULSE_NATS_DIR", "/data/nats"),
		},
		NATSURL:                e.str("PULSE_NATS_URL", "tls://nats:4222"),
		NATSTLSName:            e.str("PULSE_NATS_TLS_NAME", "nats"),
		NATSClientListen:       e.str("PULSE_NATS_CLIENT_LISTEN", "0.0.0.0:4222"),
		NATSMonitorListen:      e.str("PULSE_NATS_MONITOR_LISTEN", "0.0.0.0:8222"),
		NATSWebsocketListen:    e.str("PULSE_NATS_WEBSOCKET_LISTEN", "0.0.0.0:8080"),
		NATSWebsocketURL:       e.str("PULSE_NATS_WEBSOCKET_URL", "http://nats:8080"),
		NATSMaxFileStore:       e.bytes("PULSE_NATS_MAX_FILE_STORE", 0),
		RawHost:                e.str("PULSE_RAW_HOST", ""),
		PublicHost:             e.str("PULSE_PUBLIC_HOST", ""),
		PublicNATSURL:          e.str("PULSE_PUBLIC_NATS_URL", ""),
		PublicURL:              e.str("PULSE_PUBLIC_URL", ""),
		EventsMaxBytes:         e.bytes("PULSE_EVENTS_MAX_BYTES", 10<<30),
		PublicAddr:             e.strAllowEmpty("PULSE_PUBLIC_ADDR", ":8443"),
		AdminAddr:              e.str("PULSE_ADMIN_ADDR", "127.0.0.1:8080"),
		MetricsAddr:            e.str("PULSE_METRICS_ADDR", "127.0.0.1:9464"),
		AdminPublishedLoopback: e.bool("PULSE_ADMIN_PUBLISHED_LOOPBACK", false),
		AdminPublic:            e.bool("PULSE_ADMIN_PUBLIC", false),
		AdminPublicHost:        strings.ToLower(e.str("PULSE_ADMIN_PUBLIC_HOST", "")),
		AdminPublicPATs:        e.bool("PULSE_ADMIN_PUBLIC_TOKENS", false),
		AdminURL:               strings.TrimRight(e.str("PULSE_ADMIN_URL", ""), "/"),
		SessionIdle:            e.dur("PULSE_SESSION_IDLE", 30*time.Minute),
		SessionMax:             e.dur("PULSE_SESSION_MAX", 12*time.Hour),
		ReauthWindow:           e.dur("PULSE_REAUTH_WINDOW", 5*time.Minute),
		MFARequiredRoles:       e.listDefault("PULSE_MFA_REQUIRED_ROLES", []string{"administrator", "operator"}),
		AdminHosts:             e.list("PULSE_ADMIN_HOSTS"),
		OutboundAllow:          e.list("PULSE_OUTBOUND_ALLOW"),
		AOPCAFile:              e.str("PULSE_AOP_CA_FILE", ""),
		BanThreshold:           e.int("PULSE_BAN_THRESHOLD", 5),
		BanWindow:              e.dur("PULSE_BAN_WINDOW", 10*time.Minute),
		BanDuration:            e.dur("PULSE_BAN_DURATION", time.Hour),
		BanMax:                 e.dur("PULSE_BAN_MAX", 30*24*time.Hour),
		BanAllow:               e.list("PULSE_BAN_ALLOW"),
		HostIPs:                e.list("PULSE_HOST_IPS"),
		CFRefresh:              e.bool("PULSE_CF_RANGES_REFRESH", true),
		CFAccountID:            e.str("PULSE_CF_ACCOUNT_ID", ""),
		CFBanListID:            e.str("PULSE_CF_BANLIST_ID", ""),
		OriginCertFile:         e.str("PULSE_ORIGIN_CERT_FILE", ""),
		OriginKeyFile:          e.str("PULSE_ORIGIN_KEY_FILE", ""),
		ShutdownTimeout:        e.dur("PULSE_SHUTDOWN_TIMEOUT", 20*time.Second),
		ACMEEnabled:            e.bool("PULSE_ACME_ENABLED", false),
		ACMEDirectory:          e.str("PULSE_ACME_DIRECTORY", "https://acme-v02.api.letsencrypt.org/directory"),
		ACMEEmail:              e.str("PULSE_ACME_EMAIL", ""),
		ACMEDNSProvider:        e.str("PULSE_ACME_DNS_PROVIDER", "cloudflare"),
		ACMEChallTestSrv:       e.str("PULSE_ACME_CHALLTESTSRV_URL", ""),
		ACMEDNSResolvers:       e.list("PULSE_ACME_DNS_RESOLVERS"),
		ACMECAFile:             e.str("PULSE_ACME_CA_FILE", ""),
		ACMENATSAddr:           e.str("PULSE_ACME_NATS_ADDR", ""),
	}
	c.StatesPublic = e.bool("PULSE_STATES_PUBLIC", false)
	c.MCP = e.bool("PULSE_MCP", false)
	c.MCPOAuth = e.bool("PULSE_MCP_OAUTH", false)
	c.MCPOAuthRegistration = e.bool("PULSE_MCP_OAUTH_REGISTRATION", true)
	c.StatesMax = e.int("PULSE_STATES_MAX", StatesMaxDefault)
	c.StatesMaxWindows = e.int("PULSE_STATES_MAX_WINDOWS", min(StatesMaxWindowsDefault, StatesWindowsPerState*c.StatesMax))
	c.StatesMaxProgramBytes = e.bytes("PULSE_STATES_MAX_PROGRAM_BYTES", StatesMaxProgramBytesDefault)
	c.AlertInterval = e.dur("PULSE_ALERT_INTERVAL", time.Minute)
	if v := strings.TrimSpace(getenv("PULSE_ALERT_REPEAT")); v == "off" || v == "0" {
		c.AlertRepeat = -1
	} else {
		c.AlertRepeat = e.dur("PULSE_ALERT_REPEAT", 24*time.Hour)
	}
	c.TelegramChatID = e.str("PULSE_TELEGRAM_CHAT_ID", "")
	c.TelegramAPIURL = e.str("PULSE_TELEGRAM_API_URL", "https://api.telegram.org")
	c.TelegramMinSeverity = e.str("PULSE_TELEGRAM_MIN_SEVERITY", "warning")
	c.DiscordMinSeverity = e.str("PULSE_DISCORD_MIN_SEVERITY", "warning")
	for name, dst := range map[string]*string{"PULSE_TELEGRAM_BOT_TOKEN": &c.TelegramToken, "PULSE_DISCORD_WEBHOOK_URL": &c.DiscordWebhookURL} {
		if v, err := e.secret(name, c.Profile == ProfileProd); err != nil {
			e.errs = append(e.errs, err)
		} else {
			*dst = v
		}
	}
	c.BackupEnabled = e.bool("PULSE_BACKUP_ENABLED", false)
	c.BackupAt = e.str("PULSE_BACKUP_AT", "03:30")
	c.BackupKeepDaily = e.int("PULSE_BACKUP_KEEP_DAILY", 7)
	c.BackupKeepWeekly = e.int("PULSE_BACKUP_KEEP_WEEKLY", 4)
	c.BackupKeepMonthly = e.int("PULSE_BACKUP_KEEP_MONTHLY", 12)
	c.BackupS3Endpoint = e.str("PULSE_BACKUP_S3_ENDPOINT", "")
	c.BackupS3Bucket = e.str("PULSE_BACKUP_S3_BUCKET", "")
	c.BackupS3Prefix = e.str("PULSE_BACKUP_S3_PREFIX", "pulse/")
	c.BackupS3Region = e.str("PULSE_BACKUP_S3_REGION", "us-east-1")
	c.BackupS3Lookup = e.str("PULSE_BACKUP_S3_LOOKUP", "auto")
	c.BackupS3Insecure = e.bool("PULSE_BACKUP_S3_INSECURE", false)
	c.BackupS3CAFile = e.str("PULSE_BACKUP_S3_CA_FILE", "")
	c.BackupS3CreateBucket = e.bool("PULSE_BACKUP_S3_CREATE_BUCKET", false)
	if v, err := e.secret("PULSE_BACKUP_AGE_RECIPIENTS", false); err != nil { // public keys: plain or _FILE
		e.errs = append(e.errs, err)
	} else {
		c.BackupAgeRecipients = v
	}
	for name, dst := range map[string]*string{"PULSE_BACKUP_S3_ACCESS_KEY": &c.BackupS3AccessKey, "PULSE_BACKUP_S3_SECRET_KEY": &c.BackupS3SecretKey} {
		if v, err := e.secret(name, c.Profile == ProfileProd); err != nil {
			e.errs = append(e.errs, err)
		} else {
			*dst = v
		}
	}
	if c.ACMEEnabled && c.ACMEDNSProvider == "cloudflare" {
		if tok, err := e.secret("PULSE_ACME_CF_TOKEN", c.Profile == ProfileProd); err != nil {
			e.errs = append(e.errs, err)
		} else {
			c.ACMECFToken = tok
		}
	}
	if tok, err := e.secret("PULSE_CF_BANLIST_TOKEN", c.Profile == ProfileProd); err != nil {
		e.errs = append(e.errs, err)
	} else {
		c.CFBanListToken = tok
	}
	if c.PublicNATSURL == "" {
		host := c.RawHost
		if host == "" {
			host = "localhost"
		}
		c.PublicNATSURL = "tls://" + host + ":4222"
	}
	if c.PublicURL == "" && c.PublicHost != "" {
		c.PublicURL = "https://" + c.PublicHost
	}
	c.removedAuthMode = e.get("PULSE_AUTH_MODE")
	if c.AdminPublicHost == "" {
		c.AdminPublicHost = strings.ToLower(c.PublicHost)
	}
	if c.AdminURL == "" {
		switch {
		case c.AdminPublic && c.AdminPublicHost != "":
			c.AdminURL = "https://" + c.AdminPublicHost
		default:
			// The SSH tunnel: ssh -L 8080:127.0.0.1:8080 <host>.
			c.AdminURL = "http://127.0.0.1:8080"
		}
	}
	mk, err := e.secret("PULSE_MASTER_KEY", c.Profile == ProfileProd)
	if err != nil {
		e.errs = append(e.errs, err)
	} else if mk != "" {
		c.MasterKey, err = secretbox.ParseMasterKey(mk)
		if err != nil {
			e.errs = append(e.errs, fmt.Errorf("PULSE_MASTER_KEY: %w", err))
		}
	}
	if len(e.errs) > 0 {
		return nil, errors.Join(e.errs...)
	}
	return c, c.Validate()
}

// Validate enforces profile rules (PL-OPS-004, PL-ADM-003).
func (c *Config) Validate() error {
	var errs []error
	switch c.Profile {
	case ProfileDev, ProfileProd:
	default:
		errs = append(errs, fmt.Errorf("PULSE_PROFILE must be dev or prod, got %q", c.Profile))
	}
	if c.removedAuthMode != "" {
		errs = append(errs, errors.New("PULSE_AUTH_MODE was removed: the dashboard always requires sign-in (users, TOTP and SSO); "+
			"run `pulsed admin bootstrap` for the first administrator"))
	}
	if len(c.MasterKey) == 0 {
		errs = append(errs, errors.New("a master key is required: set PULSE_MASTER_KEY_FILE"))
	}
	if c.Profile == ProfileProd && !isLoopback(c.AdminAddr) && !c.AdminPublishedLoopback {
		errs = append(errs, fmt.Errorf("refusing admin listener %q in the prod profile: bind a loopback address, or bind inside a container and "+
			"publish only on host loopback with PULSE_ADMIN_PUBLISHED_LOOPBACK=true; use PULSE_ADMIN_PUBLIC for remote access", c.AdminAddr))
	}
	if c.AdminPublic {
		if c.PublicAddr == "" {
			errs = append(errs, errors.New("PULSE_ADMIN_PUBLIC needs the public listener (PULSE_PUBLIC_ADDR)"))
		}
		if c.AdminPublicHost == "" {
			errs = append(errs, errors.New("PULSE_ADMIN_PUBLIC needs PULSE_ADMIN_PUBLIC_HOST or PULSE_PUBLIC_HOST"))
		}
	}
	if c.AdminPublicPATs && !c.AdminPublic {
		errs = append(errs, errors.New("PULSE_ADMIN_PUBLIC_TOKENS needs PULSE_ADMIN_PUBLIC"))
	}
	if c.SessionIdle < time.Minute || c.SessionMax < c.SessionIdle || c.SessionMax > 7*24*time.Hour {
		errs = append(errs, errors.New("PULSE_SESSION_IDLE must be at least 1m and PULSE_SESSION_MAX between it and 168h"))
	}
	if c.ReauthWindow < time.Minute || (c.Profile == ProfileProd && c.ReauthWindow > 15*time.Minute) {
		errs = append(errs, errors.New("PULSE_REAUTH_WINDOW must be at least 1m (at most 15m in the prod profile)"))
	}
	for _, r := range c.MFARequiredRoles {
		if !slices.Contains([]string{"administrator", "operator", "auditor", "viewer"}, r) {
			errs = append(errs, fmt.Errorf("PULSE_MFA_REQUIRED_ROLES: unknown role %q", r))
		}
	}
	if u, err := url.Parse(c.AdminURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.Path != "" {
		errs = append(errs, fmt.Errorf("PULSE_ADMIN_URL must be an origin like https://admin.events.example.com, got %q", c.AdminURL))
	} else if c.Profile == ProfileProd && u.Scheme != "https" && !isLoopbackHost(u.Hostname()) {
		errs = append(errs, errors.New("the prod profile requires an https PULSE_ADMIN_URL unless it is the loopback tunnel"))
	}
	if (c.OriginCertFile == "") != (c.OriginKeyFile == "") {
		errs = append(errs, errors.New("PULSE_ORIGIN_CERT_FILE and PULSE_ORIGIN_KEY_FILE go together"))
	}
	if c.Profile == ProfileProd && c.PublicAddr != "" && c.OriginCertFile == "" {
		errs = append(errs, errors.New("the prod profile refuses a plain-HTTP public listener: set PULSE_ORIGIN_CERT_FILE/PULSE_ORIGIN_KEY_FILE "+
			"or disable the listener with PULSE_PUBLIC_ADDR=off"))
	}
	if c.Profile == ProfileProd && c.PublicAddr != "" && c.AOPCAFile == "" {
		errs = append(errs, errors.New("the prod profile requires Authenticated Origin Pulls on the public listener: set PULSE_AOP_CA_FILE"))
	}
	if (c.CFAccountID != "" || c.CFBanListID != "" || c.CFBanListToken != "") && (c.CFAccountID == "" || c.CFBanListID == "" || c.CFBanListToken == "") {
		errs = append(errs, errors.New("the Cloudflare ban list sync needs PULSE_CF_ACCOUNT_ID, PULSE_CF_BANLIST_ID and PULSE_CF_BANLIST_TOKEN_FILE together"))
	}
	if c.ACMEEnabled {
		if c.RawHost == "" || c.RawHost == "localhost" {
			errs = append(errs, errors.New("PULSE_ACME_ENABLED needs PULSE_RAW_HOST set to the public NATS hostname"))
		}
		switch c.ACMEDNSProvider {
		case "cloudflare":
			if c.ACMECFToken == "" {
				errs = append(errs, errors.New("PULSE_ACME_DNS_PROVIDER=cloudflare needs PULSE_ACME_CF_TOKEN_FILE"))
			}
		case "challtestsrv":
			if c.Profile == ProfileProd {
				errs = append(errs, errors.New("the prod profile refuses PULSE_ACME_DNS_PROVIDER=challtestsrv (a test-only DNS server)"))
			}
			if c.ACMEChallTestSrv == "" {
				errs = append(errs, errors.New("PULSE_ACME_DNS_PROVIDER=challtestsrv needs PULSE_ACME_CHALLTESTSRV_URL"))
			}
		default:
			errs = append(errs, fmt.Errorf("PULSE_ACME_DNS_PROVIDER must be cloudflare or challtestsrv, got %q", c.ACMEDNSProvider))
		}
	}
	if (c.TelegramToken == "") != (c.TelegramChatID == "") {
		errs = append(errs, errors.New("the Telegram notifier needs PULSE_TELEGRAM_BOT_TOKEN_FILE and PULSE_TELEGRAM_CHAT_ID together"))
	}
	if c.DiscordWebhookURL != "" && !strings.HasPrefix(c.DiscordWebhookURL, "https://") && c.Profile == ProfileProd {
		errs = append(errs, errors.New("PULSE_DISCORD_WEBHOOK_URL_FILE must contain an https:// URL"))
	}
	for k, v := range map[string]string{"PULSE_TELEGRAM_MIN_SEVERITY": c.TelegramMinSeverity, "PULSE_DISCORD_MIN_SEVERITY": c.DiscordMinSeverity} {
		switch v {
		case "info", "warning", "critical":
		default:
			errs = append(errs, fmt.Errorf("%s must be info, warning or critical, got %q", k, v))
		}
	}
	if c.BackupEnabled {
		if c.BackupS3Endpoint == "" || c.BackupS3Bucket == "" || c.BackupS3AccessKey == "" || c.BackupS3SecretKey == "" {
			errs = append(errs, errors.New("PULSE_BACKUP_ENABLED needs PULSE_BACKUP_S3_ENDPOINT, _BUCKET, _ACCESS_KEY_FILE and _SECRET_KEY_FILE"))
		}
		if strings.TrimSpace(c.BackupAgeRecipients) == "" {
			errs = append(errs, errors.New("PULSE_BACKUP_ENABLED needs PULSE_BACKUP_AGE_RECIPIENTS(_FILE): backups are always encrypted"))
		}
		if _, err := time.Parse("15:04", c.BackupAt); err != nil {
			errs = append(errs, fmt.Errorf("PULSE_BACKUP_AT must be HH:MM (UTC), got %q", c.BackupAt))
		}
		if c.BackupKeepDaily < 1 || c.BackupKeepWeekly < 0 || c.BackupKeepMonthly < 0 {
			errs = append(errs, errors.New("backup retention: keep at least 1 daily; weekly and monthly must not be negative"))
		}
		switch c.BackupS3Lookup {
		case "auto", "path", "virtual":
		default:
			errs = append(errs, fmt.Errorf("PULSE_BACKUP_S3_LOOKUP must be auto, path or virtual, got %q", c.BackupS3Lookup))
		}
		if c.Profile == ProfileProd && (c.BackupS3Insecure || c.BackupS3CreateBucket) {
			errs = append(errs, errors.New("the prod profile refuses PULSE_BACKUP_S3_INSECURE and PULSE_BACKUP_S3_CREATE_BUCKET"))
		}
	}
	if c.MCP && c.PublicAddr == "" {
		errs = append(errs, errors.New("PULSE_MCP needs the public listener (PULSE_PUBLIC_ADDR)"))
	}
	if c.MCPOAuth {
		u, err := url.Parse(c.PublicURL)
		switch {
		case !c.MCP:
			errs = append(errs, errors.New("PULSE_MCP_OAUTH needs PULSE_MCP"))
		case err != nil || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.User != nil:
			errs = append(errs, fmt.Errorf("PULSE_MCP_OAUTH needs PULSE_PUBLIC_URL (or PULSE_PUBLIC_HOST) to be an origin like https://events.example.com, got %q", c.PublicURL))
		case u.Scheme != "https" && (u.Scheme != "http" || !isLoopbackHost(u.Hostname()) || c.Profile != ProfileDev):
			errs = append(errs, errors.New("PULSE_MCP_OAUTH needs an https PULSE_PUBLIC_URL (plain http only for localhost in the dev profile)"))
		}
	}
	if c.AlertInterval < 5*time.Second {
		errs = append(errs, errors.New("PULSE_ALERT_INTERVAL must be at least 5s"))
	}
	if c.BanThreshold < 2 || c.BanWindow < time.Minute || c.BanDuration < time.Minute || c.BanMax < c.BanDuration {
		errs = append(errs, errors.New("ban settings out of range (threshold ≥ 2, window ≥ 1m, duration ≥ 1m, max ≥ duration)"))
	}
	if c.StatesMax < 1 || c.StatesMax > StatesMaxCeiling {
		errs = append(errs, fmt.Errorf("PULSE_STATES_MAX must be between 1 and %d", StatesMaxCeiling))
	} else if c.StatesMaxWindows < 0 || c.StatesMaxWindows > min(StatesWindowsPerState*c.StatesMax, StatesMaxCeiling) {
		errs = append(errs, fmt.Errorf("PULSE_STATES_MAX_WINDOWS must be between 0 and %d (4 × PULSE_STATES_MAX, at most %d)",
			min(StatesWindowsPerState*c.StatesMax, StatesMaxCeiling), StatesMaxCeiling))
	}
	if c.StatesMaxProgramBytes < StatesMaxProgramBytesMin || c.StatesMaxProgramBytes > StatesMaxProgramBytesMax {
		errs = append(errs, errors.New("PULSE_STATES_MAX_PROGRAM_BYTES must be between 1MiB and 4GiB"))
	}
	if c.EventsMaxBytes < 64<<20 {
		errs = append(errs, errors.New("PULSE_EVENTS_MAX_BYTES must be at least 64MiB"))
	}
	return errors.Join(errs...)
}

func isLoopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Dev reports whether the dev profile is active.
func (c *Config) Dev() bool { return c.Profile == ProfileDev }

type envReader struct {
	get  Getenv
	errs []error
}

// strAllowEmpty is str where "off" (or "none", "disabled") means explicitly empty, e.g. a disabled listener.
func (e *envReader) strAllowEmpty(k, def string) string {
	switch v := strings.TrimSpace(e.get(k)); v {
	case "":
		return def
	case "off", "none", "disabled":
		return ""
	default:
		return v
	}
}

func (e *envReader) list(k string) []string {
	var out []string
	for _, v := range strings.Split(e.get(k), ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, strings.ToLower(v))
		}
	}
	return out
}

// listDefault is list with a default when the variable is unset or empty; "none" is an empty list.
func (e *envReader) listDefault(k string, def []string) []string {
	switch strings.TrimSpace(strings.ToLower(e.get(k))) {
	case "":
		return def
	case "none":
		return []string{}
	}
	return e.list(k)
}

func (e *envReader) str(k, def string) string {
	if v := strings.TrimSpace(e.get(k)); v != "" {
		return v
	}
	return def
}

func (e *envReader) int(k string, def int) int {
	v := strings.TrimSpace(e.get(k))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		e.errs = append(e.errs, fmt.Errorf("%s: %w", k, err))
	}
	return n
}

func (e *envReader) bool(k string, def bool) bool {
	v := e.get(k)
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		e.errs = append(e.errs, fmt.Errorf("%s: %w", k, err))
	}
	return b
}

func (e *envReader) dur(k string, def time.Duration) time.Duration {
	v := e.get(k)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		e.errs = append(e.errs, fmt.Errorf("%s: %w", k, err))
	}
	return d
}

// bytes parses sizes like 1073741824, 10GiB, 512MiB, 60G.
func (e *envReader) bytes(k string, def int64) int64 {
	v := strings.TrimSpace(e.get(k))
	if v == "" {
		return def
	}
	n, err := ParseBytes(v)
	if err != nil {
		e.errs = append(e.errs, fmt.Errorf("%s: %w", k, err))
	}
	return n
}

// ParseBytes parses a byte size with an optional K/M/G/T (decimal) or KiB/MiB/GiB/TiB (binary) suffix.
func ParseBytes(v string) (int64, error) {
	units := []struct {
		suffix string
		mult   int64
	}{
		{"TiB", 1 << 40}, {"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10},
		{"TB", 1e12}, {"GB", 1e9}, {"MB", 1e6}, {"KB", 1e3},
		{"T", 1e12}, {"G", 1e9}, {"M", 1e6}, {"K", 1e3}, {"B", 1},
	}
	for _, u := range units {
		if strings.HasSuffix(v, u.suffix) {
			n, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimSuffix(v, u.suffix)), 64)
			if err != nil || n < 0 {
				return 0, fmt.Errorf("invalid size %q", v)
			}
			return int64(n * float64(u.mult)), nil
		}
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid size %q", v)
	}
	return n, nil
}

// secret reads NAME_FILE (preferred) or NAME. With fileOnly, the plain variable is refused (prod).
func (e *envReader) secret(name string, fileOnly bool) (string, error) {
	if p := e.get(name + "_FILE"); p != "" {
		b, err := os.ReadFile(p) //nolint:gosec // operator-supplied secret path
		if err != nil {
			return "", fmt.Errorf("%s_FILE: %w", name, err)
		}
		return strings.TrimSpace(string(b)), nil
	}
	if v := e.get(name); v != "" {
		if fileOnly {
			return "", fmt.Errorf("%s must be supplied as a file (%s_FILE) in the prod profile", name, name)
		}
		return v, nil
	}
	return "", nil
}

// Secret is the exported form of secret for feature packages (Cloudflare tokens, notifier tokens, …).
func Secret(getenv Getenv, name string, prod bool) (string, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	e := envReader{get: getenv}
	return e.secret(name, prod)
}
