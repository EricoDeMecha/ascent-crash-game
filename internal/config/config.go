// Package config loads crash.yaml, the one configuration file every binary
// reads. Precedence, lowest first: built-in defaults, the file, then
// command-line flags. Values may reference the environment as ${VAR} or
// ${VAR:-default}, which is how secrets such as the database URL stay out of
// the file.
//
// Money is written in dollars ("0.10", "10_000"), multipliers with an x
// ("1000000x") and the house edge as a percentage ("1%"). All three are
// parsed to exact integers (cents, hundredths, basis points); no floats.
package config

import (
	"bytes"
	"cmp"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"crashgame/internal/engine"
	"crashgame/internal/fair"
	"crashgame/internal/gateway"
	"crashgame/internal/keeper"
	"crashgame/internal/lease"
)

// DefaultFile is read from the working directory when no -config flag or
// $CRASH_CONFIG names a file.
const DefaultFile = "crash.yaml"

// Config is the whole file.
type Config struct {
	NATS     NATS     `yaml:"nats"`
	Database Database `yaml:"database"`
	Game     Game     `yaml:"game"`
	Engine   Engine   `yaml:"engine"`
	Keeper   Keeper   `yaml:"keeper"`
	Gateway  Gateway  `yaml:"gateway"`
	Ledger   Ledger   `yaml:"ledger"`
	Admin    Admin    `yaml:"admin"`
	Dev      Dev      `yaml:"dev"`
	Log      Log      `yaml:"log"`
}

// Admin is the house dashboard at /admin.
type Admin struct {
	// Token is the dashboard's password, sent as a bearer token. Empty turns
	// the dashboard off; cmd/dev then makes up one per run and logs it.
	Token string `yaml:"token"`
}

// NATS is the message bus and the JetStream event stream.
type NATS struct {
	URL       string        `yaml:"url"`
	Replicas  int           `yaml:"replicas"`  // JetStream replicas; 3 in production
	Retention time.Duration `yaml:"retention"` // how long the event stream keeps events
}

// Database is the Postgres ledger. Empty URL: balances live in memory.
type Database struct {
	URL string `yaml:"url"`
}

// Game holds a game's public rules. Changing them changes the published
// odds or limits, so treat edits as a release.
type Game struct {
	Name string `yaml:"name"`
	Salt string `yaml:"salt"` // public; committed before launch
	// Fairness is how crash points are made: "client_seeds" (Spribe's
	// scheme: the round's seed with the first three bettors' seeds) or
	// "salted" (the round's seed with the salt, fixed before round 1).
	// Each round records its scheme, so switching keeps history verifiable.
	Fairness      string        `yaml:"fairness"`
	ChainLength   int           `yaml:"chain_length"`
	BettingWindow time.Duration `yaml:"betting_window"`
	HouseEdge     Percent       `yaml:"house_edge"`
	CurveK        float64       `yaml:"curve_k"` // growth per ms: m(t) = e^(k·t)
	MinBet        Money         `yaml:"min_bet"`
	MaxBet        Money         `yaml:"max_bet"`
	MaxProfit     Money         `yaml:"max_profit"`
	MaxRoundLoss  Money         `yaml:"max_round_loss"`
	MaxMultiplier Multiplier    `yaml:"max_multiplier"`
	// StartingBalance is play money every new player gets. Zero for real
	// money.
	StartingBalance Money `yaml:"starting_balance"`
}

// Engine is how the engine processes run.
type Engine struct {
	LeaseTTL time.Duration `yaml:"lease_ttl"`
	Holder   string        `yaml:"holder"` // name in the lease; default host:pid
}

// Keeper is the process that holds the hash-chain secret (cmd/keeper; cmd/dev
// runs one in-process when it has a database).
type Keeper struct {
	// KMS seals the secret in the database: "local", with LocalKey, or
	// "vault", with Vault's Transit engine.
	KMS      string `yaml:"kms"`
	LocalKey string `yaml:"local_key"` // 64 hex characters; cmd/dev makes one if empty
	Vault    Vault  `yaml:"vault"`
}

// Vault locates the Transit key the keeper seals with.
type Vault struct {
	Addr      string `yaml:"addr"`
	Token     string `yaml:"token"`
	Mount     string `yaml:"mount"`
	Key       string `yaml:"key"`
	Namespace string `yaml:"namespace"`
}

// Sealer builds the configured KMS client.
func (k Keeper) Sealer() (keeper.Sealer, error) {
	switch k.KMS {
	case "local":
		if k.LocalKey == "" {
			return nil, errors.New("keeper.local_key (or $CRASH_SEAL_KEY) is required with kms: local")
		}
		key, err := keeper.ParseLocalKey(k.LocalKey)
		if err != nil {
			return nil, err
		}
		return keeper.NewLocalSealer(key)
	case "vault":
		v := k.Vault
		return keeper.NewVaultSealer(keeper.VaultConfig{Addr: v.Addr, Token: v.Token, Mount: v.Mount, Key: v.Key, Namespace: v.Namespace})
	}
	return nil, fmt.Errorf("keeper.kms %q: want local or vault", k.KMS)
}

// Gateway is the WebSocket edge.
type Gateway struct {
	Addr                string        `yaml:"addr"`
	DevAuth             bool          `yaml:"dev_auth"`
	Web                 string        `yaml:"web"` // directory served at /, e.g. cmd/dev/web; empty serves none
	Origins             []string      `yaml:"origins"`
	FlushInterval       time.Duration `yaml:"flush_interval"`
	FeedSize            int           `yaml:"feed_size"`
	SendBuffer          int           `yaml:"send_buffer"`
	ReadLimit           int64         `yaml:"read_limit"`
	RatePerSecond       float64       `yaml:"rate_per_second"`
	RateBurst           float64       `yaml:"rate_burst"`
	MaxInFlight         int           `yaml:"max_in_flight"`
	RequestTimeout      time.Duration `yaml:"request_timeout"`
	PingInterval        time.Duration `yaml:"ping_interval"`
	LeaderboardInterval time.Duration `yaml:"leaderboard_interval"`
	LeaderboardSize     int           `yaml:"leaderboard_size"`
}

// Ledger is the process that books events into Postgres.
type Ledger struct {
	OrphanAge   time.Duration `yaml:"orphan_age"`
	AdoptStream bool          `yaml:"adopt_stream"`
}

// Dev is cmd/dev: everything in one process, with bots.
type Dev struct {
	Addr     string `yaml:"addr"`
	NATSPort int    `yaml:"nats_port"`
	Bots     int    `yaml:"bots"`
	Fast     bool   `yaml:"fast"` // curve 5x faster
}

// Log configures structured logging.
type Log struct {
	Level  string `yaml:"level"`  // debug, info, warn, error
	Format string `yaml:"format"` // json or text
}

// Default is the configuration with no file at all.
func Default() Config {
	r := engine.DefaultRoundConfig()
	return Config{
		NATS:     NATS{URL: "nats://127.0.0.1:4222", Replicas: 1, Retention: 7 * 24 * time.Hour},
		Database: Database{URL: os.Getenv("CRASH_DATABASE_URL")},
		Game: Game{
			Name:          "main",
			Fairness:      fair.SchemeClientSeeds,
			ChainLength:   1_000_000,
			BettingWindow: 5 * time.Second,
			HouseEdge:     Percent(r.EdgeBP),
			CurveK:        r.Curve.K,
			MinBet:        Money(r.MinBet),
			MaxBet:        Money(r.MaxBet),
			MaxProfit:     Money(r.MaxProfit),
			MaxRoundLoss:  Money(r.MaxRoundLoss),
			MaxMultiplier: Multiplier(r.MaxMultiplier),
		},
		Engine: Engine{LeaseTTL: lease.DefaultTTL},
		Keeper: Keeper{
			KMS:      "local",
			LocalKey: os.Getenv("CRASH_SEAL_KEY"),
			Vault: Vault{
				Addr:  cmp.Or(os.Getenv("VAULT_ADDR"), "http://127.0.0.1:8200"),
				Token: os.Getenv("VAULT_TOKEN"),
				Mount: "transit",
				Key:   "crash-chain",
			},
		},
		Gateway: Gateway{
			Addr:                ":8080",
			FlushInterval:       100 * time.Millisecond,
			FeedSize:            20,
			SendBuffer:          256,
			ReadLimit:           4096,
			RatePerSecond:       10,
			RateBurst:           20,
			MaxInFlight:         4,
			RequestTimeout:      5 * time.Second,
			PingInterval:        25 * time.Second,
			LeaderboardInterval: 3 * time.Second,
			LeaderboardSize:     10,
		},
		Ledger: Ledger{OrphanAge: 5 * time.Minute},
		Dev:    Dev{Addr: "127.0.0.1:8080", NATSPort: 4222, Bots: 600},
		Log:    Log{Level: "info", Format: "json"},
	}
}

// Path picks the file to load from command-line arguments: -config or
// --config, then $CRASH_CONFIG, then DefaultFile. required is false only for
// the DefaultFile fallback, which may be absent.
func Path(args []string) (path string, required bool) {
	for i, a := range args {
		if a == "--" {
			break
		}
		name, value, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if !strings.HasPrefix(a, "-") || name != "config" {
			continue
		}
		if hasValue {
			return value, true
		}
		if i+1 < len(args) {
			return args[i+1], true
		}
	}
	if p := os.Getenv("CRASH_CONFIG"); p != "" {
		return p, true
	}
	return DefaultFile, false
}

// FromArgs loads the file Path picks, over the defaults.
func FromArgs(args []string) (Config, string, error) {
	path, required := Path(args)
	c, err := Load(path)
	if errors.Is(err, fs.ErrNotExist) && !required {
		return Default(), "", nil
	}
	if err != nil {
		return Config{}, path, err
	}
	return c, path, nil
}

// Load reads a file over the defaults and validates the result.
func Load(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	c, err := Parse(raw)
	if err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// Parse decodes YAML over the defaults and validates the result. Unknown
// keys are errors, so a misspelled setting is never silently ignored.
func Parse(raw []byte) (Config, error) {
	c := Default()
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return Config{}, err
	}
	if len(doc.Content) == 0 { // empty file
		return c, c.Validate()
	}
	expandEnv(&doc)
	// Re-encode the expanded tree so the strict decoder can check keys.
	expanded, err := yaml.Marshal(&doc)
	if err != nil {
		return Config{}, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(expanded))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
		return Config{}, err
	}
	return c, c.Validate()
}

var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(:-([^}]*))?\}`)

// expandEnv replaces ${VAR} and ${VAR:-default} in every scalar value. A
// bare $ is left alone, so salts and passwords may contain one. An unset
// variable without a default expands to nothing, as in the shell.
func expandEnv(n *yaml.Node) {
	if n.Kind == yaml.ScalarNode && strings.Contains(n.Value, "${") {
		n.Value = envRef.ReplaceAllStringFunc(n.Value, func(m string) string {
			g := envRef.FindStringSubmatch(m)
			if v := os.Getenv(g[1]); v != "" {
				return v
			}
			return g[3]
		})
		if n.Style&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle) == 0 {
			// Unquoted, so the value decides its type again: ${PORT:-4222}
			// is a number. The encoder quotes anything that would not stay
			// a plain string, such as a URL holding ": ".
			n.Tag = ""
		}
	}
	for _, c := range n.Content {
		expandEnv(c)
	}
}

// Validate checks every section.
func (c Config) Validate() error {
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	if c.NATS.URL == "" {
		bad("nats.url is required")
	}
	if c.NATS.Replicas < 1 || c.NATS.Replicas > 5 {
		bad("nats.replicas must be 1–5")
	}
	if c.NATS.Retention <= 0 {
		bad("nats.retention must be positive")
	}
	if c.Game.Name == "" {
		bad("game.name is required")
	}
	if c.Game.Fairness != fair.SchemeClientSeeds && c.Game.Fairness != fair.SchemeSalted {
		bad("game.fairness must be %s or %s", fair.SchemeClientSeeds, fair.SchemeSalted)
	}
	if c.Game.ChainLength < 1 {
		bad("game.chain_length must be positive")
	}
	if c.Game.BettingWindow < time.Second {
		bad("game.betting_window must be at least 1s")
	}
	if c.Game.StartingBalance < 0 {
		bad("game.starting_balance must not be negative")
	}
	if _, err := c.Game.Round(); err != nil {
		bad("game: %v", err)
	}
	if c.Engine.LeaseTTL < time.Second {
		bad("engine.lease_ttl must be at least 1s")
	}
	if c.Keeper.KMS != "local" && c.Keeper.KMS != "vault" {
		bad("keeper.kms must be local or vault")
	}
	if c.Keeper.LocalKey != "" {
		if _, err := keeper.ParseLocalKey(c.Keeper.LocalKey); err != nil {
			bad("keeper.local_key: %v", err)
		}
	}
	if c.Ledger.OrphanAge < time.Minute {
		bad("ledger.orphan_age must be at least 1m")
	}
	if c.Dev.Bots < 0 {
		bad("dev.bots must not be negative")
	}
	if _, err := parseLevel(c.Log.Level); err != nil {
		bad("log.level: %v", err)
	}
	if c.Log.Format != "json" && c.Log.Format != "text" {
		bad("log.format must be json or text")
	}
	return errors.Join(errs...)
}

// Round is the engine's view of the game's rules, without the salt.
func (g Game) Round() (engine.RoundConfig, error) {
	r := engine.RoundConfig{
		EdgeBP:        uint32(g.HouseEdge),
		Salt:          []byte(g.Salt),
		ClientSeeds:   g.Fairness == fair.SchemeClientSeeds,
		Curve:         engine.Curve{K: g.CurveK},
		MaxMultiplier: uint64(g.MaxMultiplier),
		MinBet:        int64(g.MinBet),
		MaxBet:        int64(g.MaxBet),
		MaxProfit:     int64(g.MaxProfit),
		MaxRoundLoss:  int64(g.MaxRoundLoss),
	}
	if g.HouseEdge < 0 || g.HouseEdge > 9999 {
		return r, fmt.Errorf("house_edge %s out of range", g.HouseEdge)
	}
	return r, r.Validate()
}

// Tuning is the gateway's settings, before Auth and Logger are filled in.
func (g Gateway) Tuning() gateway.Config {
	return gateway.Config{
		OriginPatterns:      g.Origins,
		FlushInterval:       g.FlushInterval,
		FeedSize:            g.FeedSize,
		SendBuffer:          g.SendBuffer,
		ReadLimit:           g.ReadLimit,
		RatePerSecond:       g.RatePerSecond,
		RateBurst:           g.RateBurst,
		MaxInFlight:         g.MaxInFlight,
		RequestTimeout:      g.RequestTimeout,
		PingInterval:        g.PingInterval,
		LeaderboardInterval: g.LeaderboardInterval,
		LeaderboardSize:     g.LeaderboardSize,
	}
}

// Logger builds the configured logger on stderr.
func (l Log) Logger() *slog.Logger {
	level, _ := parseLevel(l.Level)
	opts := &slog.HandlerOptions{Level: level}
	if l.Format == "text" {
		return slog.New(slog.NewTextHandler(os.Stderr, opts))
	}
	return slog.New(slog.NewJSONHandler(os.Stderr, opts))
}

func parseLevel(s string) (slog.Level, error) {
	var l slog.Level
	err := l.UnmarshalText([]byte(s))
	return l, err
}

// ---------------------------------------------------------------- scalars

// Money is cents, written in dollars: 1000, "1000.50", "10_000", "$0.10".
type Money int64

func (m *Money) UnmarshalYAML(n *yaml.Node) error {
	v, err := parseFixed2(strings.TrimPrefix(n.Value, "$"))
	if err != nil {
		return fmt.Errorf("line %d: money %q: %w", n.Line, n.Value, err)
	}
	*m = Money(v)
	return nil
}

func (m Money) MarshalYAML() (any, error) { return m.String(), nil }

func (m Money) String() string {
	sign := ""
	if m < 0 {
		sign, m = "-", -m
	}
	return fmt.Sprintf("%s%d.%02d", sign, m/100, m%100)
}

// Multiplier is hundredths, written as "2.5x", "1000000x" or a bare number.
type Multiplier uint64

func (x *Multiplier) UnmarshalYAML(n *yaml.Node) error {
	v, err := parseFixed2(strings.TrimSuffix(strings.TrimSpace(n.Value), "x"))
	if err == nil && v < 0 {
		err = errors.New("must not be negative")
	}
	if err != nil {
		return fmt.Errorf("line %d: multiplier %q: %w", n.Line, n.Value, err)
	}
	*x = Multiplier(v)
	return nil
}

func (x Multiplier) MarshalYAML() (any, error) { return engine.FormatX(uint64(x)), nil }

// Percent is basis points, written as "1%", "0.5%" or a bare number of
// percent.
type Percent int64

func (p *Percent) UnmarshalYAML(n *yaml.Node) error {
	v, err := parseFixed2(strings.TrimSuffix(strings.TrimSpace(n.Value), "%"))
	if err != nil {
		return fmt.Errorf("line %d: percentage %q: %w", n.Line, n.Value, err)
	}
	*p = Percent(v)
	return nil
}

func (p Percent) MarshalYAML() (any, error) { return p.String(), nil }

func (p Percent) String() string { return fmt.Sprintf("%d.%02d%%", p/100, p%100) }

// parseFixed2 parses a decimal with at most two fractional digits into
// hundredths, exactly. Underscores and commas group digits.
func parseFixed2(s string) (int64, error) {
	s = strings.NewReplacer("_", "", ",", "").Replace(strings.TrimSpace(s))
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	whole, frac, _ := strings.Cut(s, ".")
	if whole == "" && frac == "" {
		return 0, errors.New("empty")
	}
	if len(frac) > 2 {
		return 0, errors.New("at most two decimal places")
	}
	for len(frac) < 2 {
		frac += "0"
	}
	if whole == "" {
		whole = "0"
	}
	w, err := strconv.ParseUint(whole, 10, 63)
	if err != nil {
		return 0, errors.New("not a number")
	}
	f, err := strconv.ParseUint(frac, 10, 8)
	if err != nil {
		return 0, errors.New("not a number")
	}
	if w > (1<<63-1-f)/100 {
		return 0, errors.New("too large")
	}
	v := int64(w*100 + f)
	if neg {
		v = -v
	}
	return v, nil
}

// Write saves the configuration as YAML, every setting included.
func (c Config) Write(path string) error {
	b, err := c.Marshal()
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}

// Marshal renders the configuration as YAML, every setting included. The
// database URL is replaced by a placeholder when it holds a password, and so
// are the keeper's local key and Vault token.
func (c Config) Marshal() ([]byte, error) {
	if c.Keeper.LocalKey != "" {
		c.Keeper.LocalKey = "xxxxx"
	}
	if c.Keeper.Vault.Token != "" {
		c.Keeper.Vault.Token = "xxxxx"
	}
	if u, err := url.Parse(c.Database.URL); err == nil && u.User != nil {
		if _, ok := u.User.Password(); ok {
			u.User = url.UserPassword(u.User.Username(), "xxxxx")
			c.Database.URL = u.String()
		}
	}
	return yaml.Marshal(c)
}

// Set parses a flag value, in dollars.
func (m *Money) Set(s string) error {
	v, err := parseFixed2(strings.TrimPrefix(s, "$"))
	if err != nil {
		return err
	}
	*m = Money(v)
	return nil
}

// Bind loads the configuration for a binary, from the file Path picks, and
// registers -config and -print-config on fs. Register the binary's own
// flags on the returned Config's fields, so they override the file, then
// call finish after fs.Parse: it validates the result and handles
// -print-config. Errors exit with status 2, as flag errors do.
func Bind(fs *flag.FlagSet, args []string) (c *Config, finish func()) {
	cfg, path, err := FromArgs(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		os.Exit(2)
	}
	fs.String("config", path, "configuration file (default ./"+DefaultFile+" if present, or $CRASH_CONFIG)")
	print := fs.Bool("print-config", false, "print the effective configuration, flags included, and exit")
	return &cfg, func() {
		if err := cfg.Validate(); err != nil {
			fmt.Fprintln(os.Stderr, "config:", err)
			os.Exit(2)
		}
		if *print {
			b, _ := cfg.Marshal()
			os.Stdout.Write(b)
			os.Exit(0)
		}
	}
}
