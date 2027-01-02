// SPDX-License-Identifier: Apache-2.0

// Package config reads the bootstrap settings: only what the service needs to
// open its database and listeners. Everything else is kept in the database.
package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/pflag"
	"github.com/spf13/viper"

	"github.com/Work-Fort/Factory/internal/domain"
)

const (
	envPrefix   = "FACTORY"
	defaultBind = "127.0.0.1"
	defaultPort = 17400
)

// TLS configures the main listener's certificate. It is plain HTTP without one.
type TLS struct {
	CertFile string
	KeyFile  string
}

// S3 configures object storage. Blobs are only kept in DataDir when Endpoint is "".
type S3 struct {
	Endpoint       string
	PublicEndpoint string
	Region         string
	Bucket         string
	Prefix         string
	AccessKeyID    string
	SecretKeyFile  string
	PathStyle      bool
	// EncryptionKeyFile holds the key ring for blobs in object storage.
	EncryptionKeyFile string
}

// MTLS configures the client-certificate listener. It is off when Addr is "".
type MTLS struct {
	Addr         string
	CertFile     string
	KeyFile      string
	ClientCAFile string
	SANSuffix    string
}

// OIDC configures bearer tokens. They are all refused when Issuer is "".
type OIDC struct {
	Issuer     string
	JWKSURL    string
	Audiences  []string
	CACertFile string
}

// Hive configures where the team directory comes from. Without a URL grants to
// projects apply to nobody.
type Hive struct {
	URL        string
	CACertFile string
	CertFile   string
	KeyFile    string
}

// Config is the validated bootstrap configuration.
type Config struct {
	Addr            string
	PublicURL       string
	DB              string
	DataDir         string             // "" to keep nothing on the disk, which needs S3 or domain.StorageDB
	StorageMode     domain.StorageMode // of a new database; "" to choose by what is configured
	LogLevel        string
	TLS             TLS
	S3              S3
	MTLS            MTLS
	OIDC            OIDC
	Hive            Hive
	BootstrapAdmins []domain.Principal
}

// AddFlags declares every setting on flags. Each is also read from the
// environment (--mtls-cert is FACTORY_MTLS_CERT) and the config file.
func AddFlags(flags *pflag.FlagSet) {
	flags.String("config", "", "config file (default <XDG_CONFIG_HOME>/factory/config.yaml, if it exists)")
	flags.String("bind", defaultBind, "address of the bearer-token listener")
	flags.Int("port", defaultPort, "port of the bearer-token listener")
	flags.String("public-url", "", "where clients find the bearer-token listener (default: by the Host header)")
	flags.String("db", "", "SQLite database file, or postgres:// URL (default <XDG_STATE_HOME>/factory/factory.db)")
	flags.String("data-dir", "", "directory for blobs and unfinished uploads (default <XDG_STATE_HOME>/factory/data, or none with --s3-endpoint or --storage-mode db)")
	flags.String("storage-mode", "", "where a new database has blobs kept: local, s3, dual or db; read once per database (default s3 with --s3-endpoint, or else local)")
	flags.String("tls-cert", "", "server certificate of the bearer-token listener (PEM); empty serves plain HTTP")
	flags.String("tls-key", "", "key of --tls-cert (PEM)")
	flags.String("s3-endpoint", "", "URL of S3-compatible storage for blobs; empty keeps them in --data-dir")
	flags.String("s3-public-endpoint", "", "URL by which clients reach the storage (default --s3-endpoint)")
	flags.String("s3-region", "auto", "region of the bucket")
	flags.String("s3-bucket", "", "bucket for blobs")
	flags.String("s3-prefix", "", "prefix of the names of all objects")
	flags.String("s3-access-key-id", "", "ID of the storage's access key")
	flags.String("s3-secret-key-file", "", "file with the secret of --s3-access-key-id")
	flags.String("s3-encryption-key-file", "", "key ring to encrypt blobs in object storage with: lines of <key ID>:<base64 of 32 bytes>, the active key first")
	flags.Bool("s3-path-style", false, "address the bucket in the path, not the host name")
	flags.String("log-level", "info", "debug, info, warn or error")
	flags.String("mtls-addr", "", "host:port of the client-certificate listener; empty turns it off")
	flags.String("mtls-cert", "", "server certificate of the client-certificate listener (PEM)")
	flags.String("mtls-key", "", "key of --mtls-cert (PEM)")
	flags.String("mtls-client-ca", "", "authorities that client certificates must chain to (PEM)")
	flags.String("mtls-san-suffix", "", "domain of the callers' DNS SANs: agents.example takes <name>.agents.example")
	flags.String("oidc-issuer", "", "exact iss claim of accepted tokens; empty refuses every token")
	flags.String("oidc-jwks-url", "", "URL of the issuer's keys (default: found by OIDC discovery)")
	flags.StringSlice("oidc-audiences", nil, "accepted aud claims; needed with --oidc-issuer")
	flags.String("oidc-ca-cert", "", "more authorities to trust for the issuer's HTTPS (PEM)")
	flags.String("hive-url", "", "base URL of Hive, for its team directory; empty turns it off")
	flags.String("hive-ca-cert", "", "more authorities to trust for Hive's HTTPS (PEM)")
	flags.String("hive-client-cert", "", "client certificate to sign in to Hive with (PEM)")
	flags.String("hive-client-key", "", "key of --hive-client-cert (PEM)")
	flags.StringSlice("bootstrap-admin", nil, "first service admins, as user:<sub> or mtls:<name>; read once per database")
}

// Load reads the settings from flags, the environment and the config file, in
// that order of precedence, and validates them.
func Load(flags *pflag.FlagSet) (*Config, error) {
	v := viper.New()
	v.SetEnvPrefix(envPrefix)
	v.SetEnvKeyReplacer(strings.NewReplacer("-", "_"))
	v.AutomaticEnv()
	if err := v.BindPFlags(flags); err != nil {
		return nil, err
	}

	file, explicit := v.GetString("config"), true
	if file == "" {
		explicit = false
		// Without a home directory there is no default file, which is fine.
		if dir, err := xdgDir("XDG_CONFIG_HOME", ".config"); err == nil {
			file = filepath.Join(dir, "config.yaml")
		}
	}
	if file != "" {
		v.SetConfigFile(file)
		if err := v.ReadInConfig(); err != nil && (explicit || !errors.Is(err, os.ErrNotExist)) {
			return nil, fmt.Errorf("read config: %w", err)
		}
	}

	port := v.GetInt("port")
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("port %q is not between 1 and 65535", v.GetString("port"))
	}
	cfg := &Config{
		Addr:      net.JoinHostPort(v.GetString("bind"), strconv.Itoa(port)),
		PublicURL: strings.TrimRight(v.GetString("public-url"), "/"),
		DB:        v.GetString("db"),
		DataDir:   v.GetString("data-dir"),
		LogLevel:  v.GetString("log-level"),

		StorageMode: domain.StorageMode(v.GetString("storage-mode")),

		TLS: TLS{CertFile: v.GetString("tls-cert"), KeyFile: v.GetString("tls-key")},
		S3: S3{
			Endpoint:       v.GetString("s3-endpoint"),
			PublicEndpoint: v.GetString("s3-public-endpoint"),
			Region:         v.GetString("s3-region"),
			Bucket:         v.GetString("s3-bucket"),
			Prefix:         v.GetString("s3-prefix"),
			AccessKeyID:    v.GetString("s3-access-key-id"),
			SecretKeyFile:  v.GetString("s3-secret-key-file"),
			PathStyle:      v.GetBool("s3-path-style"),

			EncryptionKeyFile: v.GetString("s3-encryption-key-file"),
		},
		MTLS: MTLS{
			Addr:         v.GetString("mtls-addr"),
			CertFile:     v.GetString("mtls-cert"),
			KeyFile:      v.GetString("mtls-key"),
			ClientCAFile: v.GetString("mtls-client-ca"),
			SANSuffix:    strings.Trim(v.GetString("mtls-san-suffix"), "."),
		},
		OIDC: OIDC{
			Issuer:     v.GetString("oidc-issuer"),
			JWKSURL:    v.GetString("oidc-jwks-url"),
			Audiences:  list(v, "oidc-audiences"),
			CACertFile: v.GetString("oidc-ca-cert"),
		},
		Hive: Hive{
			URL:        v.GetString("hive-url"),
			CACertFile: v.GetString("hive-ca-cert"),
			CertFile:   v.GetString("hive-client-cert"),
			KeyFile:    v.GetString("hive-client-key"),
		},
	}
	for _, s := range list(v, "bootstrap-admin") {
		p, err := domain.ParsePrincipal(s)
		if err != nil {
			return nil, fmt.Errorf("bootstrap-admin: %w", err)
		}
		if p.Type != domain.PrincipalUser && p.Type != domain.PrincipalMTLS {
			return nil, fmt.Errorf("bootstrap-admin: %q must be user:<sub> or mtls:<name>", s)
		}
		cfg.BootstrapAdmins = append(cfg.BootstrapAdmins, p)
	}
	// With object storage, or blobs in the database, the disk is only used if it is
	// asked for.
	needsDir := cfg.DataDir == "" && cfg.S3.Endpoint == "" && cfg.StorageMode != domain.StorageDB
	if cfg.DB == "" || needsDir {
		dir, err := xdgDir("XDG_STATE_HOME", ".local/state")
		if err != nil {
			return nil, fmt.Errorf("no place for the data, set db and data-dir: %w", err)
		}
		if cfg.DB == "" {
			cfg.DB = filepath.Join(dir, "factory.db")
		}
		if needsDir {
			cfg.DataDir = filepath.Join(dir, "data")
		}
	}
	return cfg, cfg.validate()
}

func (c *Config) validate() error {
	if c.StorageMode != "" {
		if err := c.StorageMode.Check(); err != nil {
			return fmt.Errorf("storage-mode: %w", err)
		}
	}
	if (c.TLS.CertFile == "") != (c.TLS.KeyFile == "") {
		return errors.New("tls-cert and tls-key must be set together")
	}
	if c.PublicURL != "" {
		// Clients send their credentials there.
		if err := CheckURL(c.PublicURL); err != nil {
			return fmt.Errorf("public-url: %w", err)
		}
	}
	if err := c.S3.validate(); err != nil {
		return err
	}
	m := c.MTLS
	set := 0
	for _, s := range []string{m.Addr, m.CertFile, m.KeyFile, m.ClientCAFile, m.SANSuffix} {
		if s != "" {
			set++
		}
	}
	if set != 0 && set != 5 {
		return errors.New("mtls-addr, mtls-cert, mtls-key, mtls-client-ca and mtls-san-suffix must be set together")
	}
	h := c.Hive
	if h.URL == "" && h != (Hive{}) {
		return errors.New("the hive settings need hive-url")
	}
	if (h.CertFile == "") != (h.KeyFile == "") {
		return errors.New("hive-client-cert and hive-client-key must be set together")
	}
	if h.URL != "" {
		if err := CheckURL(h.URL); err != nil {
			return fmt.Errorf("hive-url: %w", err)
		}
	}
	o := c.OIDC
	if o.Issuer == "" {
		if o.JWKSURL != "" || len(o.Audiences) > 0 || o.CACertFile != "" {
			return errors.New("the oidc settings need oidc-issuer")
		}
		return nil
	}
	if len(o.Audiences) == 0 {
		return errors.New("oidc-issuer needs oidc-audiences")
	}
	if err := CheckURL(o.Issuer); err != nil {
		return fmt.Errorf("oidc-issuer: %w", err)
	}
	if o.JWKSURL != "" {
		if err := CheckURL(o.JWKSURL); err != nil {
			return fmt.Errorf("oidc-jwks-url: %w", err)
		}
	}
	return nil
}

func (s S3) validate() error {
	if s.Endpoint == "" {
		if s.PublicEndpoint != "" || s.Bucket != "" || s.Prefix != "" || s.AccessKeyID != "" || s.SecretKeyFile != "" || s.EncryptionKeyFile != "" {
			return errors.New("the s3 settings need s3-endpoint")
		}
		return nil
	}
	if s.Bucket == "" || s.Region == "" || s.AccessKeyID == "" || s.SecretKeyFile == "" {
		return errors.New("s3-endpoint needs s3-bucket, s3-region, s3-access-key-id and s3-secret-key-file")
	}
	for _, raw := range []string{s.Endpoint, s.PublicEndpoint} {
		if raw == "" {
			continue
		}
		if err := CheckURL(raw); err != nil {
			return fmt.Errorf("s3 endpoint: %w", err)
		}
	}
	return nil
}

// CheckURL refuses a URL whose traffic could be read or forged on the way: it
// must be HTTPS, or plain HTTP on this machine itself.
func CheckURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	ip := net.ParseIP(u.Hostname())
	loopback := u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback())
	if u.Host == "" || (u.Scheme != "https" && (u.Scheme != "http" || !loopback)) {
		return fmt.Errorf("%q must be an https:// URL (http:// only on loopback)", raw)
	}
	return nil
}

// list reads a setting that is a list in the file and on the command line, and
// comma-separated in the environment.
func list(v *viper.Viper, key string) []string {
	var out []string
	for _, item := range v.GetStringSlice(key) {
		for s := range strings.SplitSeq(item, ",") {
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

func xdgDir(env, fallback string) (string, error) {
	base := os.Getenv(env)
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		base = filepath.Join(home, fallback)
	}
	return filepath.Join(base, "factory"), nil
}
