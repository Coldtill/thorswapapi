// Package config reads the service configuration from environment variables.
package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config is the full service configuration.
type Config struct {
	ListenAddr   string
	DatabasePath string
	LogLevel     string

	ThornodeURL string
	MidgardURL  string
	HTTPTimeout time.Duration

	// Hot wallet used to register reference memos. Without one the service
	// can only answer dry quotes.
	Mnemonic   string
	PrivateKey string
	ChainID    string
	AddressHRP string
	GasLimit   uint64

	// APIKeys, when non-empty, are required on quote, status and submit calls.
	APIKeys []string

	// Affiliate is a THORName (or thor address) collecting AffiliateBps.
	Affiliate    string
	AffiliateBps int

	StreamingInterval int
	StreamingQuantity int

	// MaxAmountDeviationBps bounds how far the payable amount may be from the
	// requested one once the reference digits are embedded.
	MaxAmountDeviationBps int
	// MaxLimitDriftBps bounds how far the registered price limit may be from
	// the ideal one before the reference is re-registered.
	MaxLimitDriftBps int
	// MaxRegistrations caps registration attempts (and RUNE spent) per quote.
	MaxRegistrations int

	AllowTokenOrigins   bool
	AllowedOrigins      []string
	AllowedDestinations []string

	// OneClickAssetIDs lists assets under their 1Click ids where known.
	OneClickAssetIDs bool
	// IncludeDepositMemo returns the reference as depositMemo in quotes.
	IncludeDepositMemo bool

	PollInterval       time.Duration
	DeadlineMargin     time.Duration
	MinDeadlineWindow  time.Duration
	LateDepositGrace   time.Duration
	RegistrationWait   time.Duration
	ChainStateCacheTTL time.Duration
}

// EnvOr returns the trimmed value of an environment variable, or def when unset.
func EnvOr(key, def string) string { return env(key, def) }

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return def
}

func list(key string) []string {
	var out []string
	for _, p := range strings.Split(os.Getenv(key), ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// Load reads and validates the configuration.
func Load() (*Config, error) {
	var errs []error
	integer := func(key string, def, min, max int) int {
		v, err := strconv.Atoi(env(key, strconv.Itoa(def)))
		if err != nil || v < min || v > max {
			errs = append(errs, fmt.Errorf("%s must be an integer between %d and %d", key, min, max))
			return def
		}
		return v
	}
	duration := func(key string, def time.Duration) time.Duration {
		v, err := time.ParseDuration(env(key, def.String()))
		if err != nil || v <= 0 {
			errs = append(errs, fmt.Errorf("%s must be a positive duration such as 30s or 15m", key))
			return def
		}
		return v
	}
	boolean := func(key string, def bool) bool {
		v, err := strconv.ParseBool(env(key, strconv.FormatBool(def)))
		if err != nil {
			errs = append(errs, fmt.Errorf("%s must be true or false", key))
			return def
		}
		return v
	}

	c := &Config{
		ListenAddr:   env("LISTEN_ADDR", ":8080"),
		DatabasePath: env("DATABASE_PATH", "./data/thorswap.db"),
		LogLevel:     strings.ToLower(env("LOG_LEVEL", "info")),
		ThornodeURL:  env("THORNODE_URL", "https://gateway.liquify.com/chain/thorchain_api"),
		MidgardURL:   env("MIDGARD_URL", "https://gateway.liquify.com/chain/thorchain_midgard"),
		Mnemonic:     os.Getenv("THOR_MNEMONIC"),
		PrivateKey:   os.Getenv("THOR_PRIVATE_KEY"),
		ChainID:      env("THOR_CHAIN_ID", "thorchain-1"),
		AddressHRP:   env("THOR_ADDRESS_PREFIX", "thor"),
		APIKeys:      list("API_KEYS"),
		Affiliate:    env("AFFILIATE", ""),

		AllowedOrigins:      list("ALLOWED_ORIGIN_ASSETS"),
		AllowedDestinations: list("ALLOWED_DESTINATION_ASSETS"),
	}
	c.HTTPTimeout = duration("UPSTREAM_TIMEOUT", 20*time.Second)
	c.GasLimit = uint64(integer("THOR_GAS_LIMIT", 600_000_000, 1, 2_000_000_000))
	c.AffiliateBps = integer("AFFILIATE_BPS", 0, 0, 1000)
	c.StreamingInterval = integer("STREAMING_INTERVAL", 1, 0, 1000)
	c.StreamingQuantity = integer("STREAMING_QUANTITY", 0, 0, 10000)
	c.MaxAmountDeviationBps = integer("MAX_AMOUNT_DEVIATION_BPS", 500, 1, 10000)
	c.MaxLimitDriftBps = integer("MAX_LIMIT_DRIFT_BPS", 10, 1, 10000)
	c.MaxRegistrations = integer("MAX_REGISTRATIONS_PER_QUOTE", 3, 1, 10)
	c.AllowTokenOrigins = boolean("ALLOW_TOKEN_ORIGINS", false)
	c.OneClickAssetIDs = boolean("ONECLICK_ASSET_IDS", true)
	c.IncludeDepositMemo = boolean("INCLUDE_DEPOSIT_MEMO", true)
	c.PollInterval = duration("POLL_INTERVAL", 10*time.Second)
	c.DeadlineMargin = duration("DEADLINE_MARGIN", 30*time.Minute)
	c.MinDeadlineWindow = duration("MIN_DEADLINE_WINDOW", 5*time.Minute)
	c.LateDepositGrace = duration("LATE_DEPOSIT_GRACE", 24*time.Hour)
	c.RegistrationWait = duration("REGISTRATION_WAIT", 45*time.Second)
	c.ChainStateCacheTTL = duration("CHAIN_STATE_CACHE_TTL", 15*time.Second)

	if c.Mnemonic != "" && c.PrivateKey != "" {
		errs = append(errs, errors.New("set only one of THOR_MNEMONIC and THOR_PRIVATE_KEY"))
	}
	if c.AffiliateBps > 0 && c.Affiliate == "" {
		errs = append(errs, errors.New("AFFILIATE_BPS requires AFFILIATE"))
	}
	for _, u := range []struct{ key, val string }{{"THORNODE_URL", c.ThornodeURL}, {"MIDGARD_URL", c.MidgardURL}} {
		if !strings.HasPrefix(u.val, "http://") && !strings.HasPrefix(u.val, "https://") {
			errs = append(errs, fmt.Errorf("%s must be an http(s) URL", u.key))
		}
	}
	return c, errors.Join(errs...)
}

// HasWallet reports whether a signing key is configured.
func (c *Config) HasWallet() bool { return c.Mnemonic != "" || c.PrivateKey != "" }
