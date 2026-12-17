package config

import (
	"errors"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// Validate is offline: it never connects, rotates secrets or logs their values.
// Call before opening any dependencies. Development/test retain local fixtures.
func (c Config) Validate(role string) error {
	var problems []string
	add := func(value string) { problems = append(problems, value) }
	env := strings.ToLower(strings.TrimSpace(c.AppEnv))
	switch env {
	case "development", "test", "production", "staging":
	default:
		add("APP_ENV must be development, test, staging or production")
	}
	proxyCount := 0
	for _, raw := range strings.Split(c.TrustedProxyCIDRs, ",") {
		if raw = strings.TrimSpace(raw); raw != "" {
			prefix, err := netip.ParsePrefix(raw)
			if err != nil || prefix.Bits() == 0 {
				add("TRUSTED_PROXY_CIDRS must contain explicit non-universal CIDRs")
				break
			}
			proxyCount++
		}
	}
	if role != "api" && role != "worker" && role != "migrate" {
		add("service role must be api, worker or migrate")
	}
	if role == "worker" && strings.ToLower(strings.TrimSpace(c.WorkerRoles)) == "media" && (c.DatabaseMaxConns > 2 || (!c.AsyncVideoProcessing && !c.AsyncImageProcessing)) {
		add("media requires explicit async image/video processing and DB_MAX_CONNS<=2")
	}
	if c.StreamVideoEnabled && (!regexp.MustCompile(`^[a-f0-9]{32}$`).MatchString(c.CloudflareAccountID) || len(c.CloudflareStreamToken) < 20) {
		add("CLOUDFLARE_STREAM_ENABLED requires CLOUDFLARE_ACCOUNT_ID and CLOUDFLARE_STREAM_API_TOKEN")
	}
	if r2 := []string{c.R2AccessKeyID, c.R2SecretAccessKey, c.R2UploadBucket, c.R2VideoBucket, c.R2VideoPublicBase}; strings.Join(r2, "") != "" {
		if !c.R2Configured() || !regexp.MustCompile(`^[a-f0-9]{32}$`).MatchString(c.CloudflareAccountID) || !strings.HasPrefix(c.R2VideoPublicBase, "https://") || c.R2UploadBucket == c.R2VideoBucket {
			add("R2 needs CLOUDFLARE_ACCOUNT_ID, R2_ACCESS_KEY_ID, R2_SECRET_ACCESS_KEY, two different buckets (R2_UPLOAD_BUCKET, R2_VIDEO_BUCKET) and an https R2_VIDEO_PUBLIC_BASE")
		}
	}
	if role == "api" && (c.AsyncVideoProcessing || c.AsyncImageProcessing) && c.RunInlineWorkers {
		add("ASYNC_VIDEO_PROCESSING requires a separate media worker")
	}
	if role == "worker" || (role == "api" && c.RunInlineWorkers) {
		if _, err := c.WorkerRoleNames(); err != nil {
			add(err.Error())
		}
	}
	if env != "production" && env != "staging" {
		return validationError(problems)
	}
	if role != "migrate" {
		if c.EnableDevLogin {
			add("ENABLE_DEV_LOGIN must be false")
		}
		if len(strings.TrimSpace(c.JWTSecret)) < 32 {
			add("JWT_SECRET must contain at least 32 bytes of a securely generated secret")
		}
		if c.AdminBootstrapToken != "" {
			add("ADMIN_BOOTSTRAP_TOKEN must be unset; use authenticated admin accounts")
		}
		if c.EnableMockPayments {
			add("ENABLE_MOCK_PAYMENTS must be false")
		}
	}
	if role == "api" {
		if proxyCount == 0 {
			add("TRUSTED_PROXY_CIDRS must identify the verified ingress hops before serving proxied traffic")
		}
		if c.RunMigrations {
			add("RUN_MIGRATIONS must be false; use the separate migration command")
		}
		if c.RunInlineWorkers {
			add("RUN_INLINE_WORKERS must be false; use the separate worker service")
		}
		if c.HTTPMaxInFlight < 1 {
			add("HTTP_MAX_IN_FLIGHT must be positive")
		}
		for _, origin := range strings.Split(c.AllowedOrigins, ",") {
			u, err := url.Parse(strings.TrimSpace(origin))
			if err != nil || u.Scheme != "https" || u.Hostname() == "" || strings.Contains(origin, "*") || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
				add("ALLOWED_ORIGINS must contain exact HTTPS origins")
				break
			}
		}
	}
	if c.DatabaseMaxConns < 2 || c.DatabaseMinConns < 0 || c.DatabaseMinConns > c.DatabaseMaxConns {
		add("DB_MIN_CONNS/DB_MAX_CONNS must define a bounded valid pool")
	}
	if c.DatabaseReadURL != "" && c.DatabaseReadURL != c.DatabaseURL && (c.DatabaseReadMaxConns < 2 || c.DatabaseReadMinConns < 0 || c.DatabaseReadMinConns > c.DatabaseReadMaxConns) {
		add("DB_READ_MIN_CONNS/DB_READ_MAX_CONNS must define a bounded valid read pool")
	}
	urls := []struct{ name, value string }{{"DATABASE_URL", c.DatabaseURL}, {"DATABASE_READ_URL", c.DatabaseReadURL}}
	vpnHost := strings.TrimSpace(c.DatabaseVerifiedVPNHost)
	if vpnHost != "" {
		ip, err := netip.ParseAddr(vpnHost)
		if err != nil || !ip.IsPrivate() || ip.Zone() != "" {
			add("DB_VERIFIED_VPN_HOST must be the exact private IP of an independently verified encrypted tunnel peer")
			vpnHost = ""
		}
	}
	if role == "migrate" {
		urls = []struct{ name, value string }{{"MIGRATION_DATABASE_URL", c.MigrationDatabaseURL}}
	}
	for _, item := range urls {
		if item.value == "" && item.name == "DATABASE_READ_URL" {
			continue
		}
		if !verifiedPostgresTLS(item.value) && !pinnedVPNDatabase(item.value, vpnHost) {
			add(item.name + " must use verified TLS (sslmode=verify-full) or exactly match DB_VERIFIED_VPN_HOST on an independently verified encrypted tunnel")
		}
	}
	if role != "migrate" {
		options, err := c.RedisOptions()
		if err != nil || options == nil {
			add("Redis URL or TLS CA configuration is invalid")
		} else {
			host, _, splitErr := net.SplitHostPort(options.Addr)
			ip, _ := netip.ParseAddr(host)
			loopback := splitErr == nil && (host == "localhost" || ip.IsLoopback())
			if !loopback && (options.TLSConfig == nil || options.TLSConfig.InsecureSkipVerify) {
				add("Redis must use certificate-verified TLS except on loopback")
			}
			if options.Password == "" {
				add("Redis authentication must be configured")
			}
		}
	}
	return validationError(problems)
}

func verifiedPostgresTLS(raw string) bool {
	if strings.TrimSpace(raw) == "" {
		return false
	}
	c, err := pgconn.ParseConfig(raw)
	if err != nil || c.TLSConfig == nil || c.TLSConfig.InsecureSkipVerify || c.TLSConfig.ServerName == "" {
		return false
	}
	for _, fallback := range c.Fallbacks {
		if fallback.TLSConfig == nil || fallback.TLSConfig.InsecureSkipVerify || fallback.TLSConfig.ServerName == "" {
			return false
		}
	}
	return true
}

// This validates an operator-approved transport policy, not the host's live VPN.
// Exact literal IP matching avoids DNS changes or fallback hosts bypassing it.
func pinnedVPNDatabase(raw, peer string) bool {
	if peer == "" {
		return false
	}
	c, err := pgconn.ParseConfig(raw)
	if err != nil || c.Host != peer {
		return false
	}
	for _, fallback := range c.Fallbacks {
		if fallback.Host != peer {
			return false
		}
	}
	return true
}

func validationError(problems []string) error {
	if len(problems) == 0 {
		return nil
	}
	return errors.New("configuration rejected: " + strings.Join(problems, "; "))
}
