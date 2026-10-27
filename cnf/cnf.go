package cnf

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/caarlos0/env"
)

const minWebhookSecretLen = 32

var webhookSecretRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// Cnf the config object with configuration parameters
type Cnf struct {
	// WebhookSecret is the secret path segment of the webhook URL
	WebhookSecret string `env:"WEBHOOK_SECRET"`
	// FBSHost is the public base URL Monobank reaches the service at
	FBSHost string `env:"FBS_HOST"`
	// RegisterWebhook makes the service set the Monobank webhook at startup.
	// Off by default: registering replaces the webhook configured for the token.
	RegisterWebhook  bool   `env:"MONO_REGISTER_WEBHOOK" envDefault:"false"`
	MonobankAPIToken string `env:"MONOBANK_API_TOKEN"`

	FFIToken string `env:"FFI_TOKEN"`
	FFIURL   string `env:"FFI_URL"`

	LogLevel   string `env:"LOG_LEVEL" envDefault:"info"`
	ListenAddr string `env:"LISTEN_ADDRESS" envDefault:":3000"`

	SpoolDir         string `env:"SPOOL_DIR" envDefault:"/data/spool"`
	SpoolMaxAttempts int    `env:"SPOOL_MAX_ATTEMPTS" envDefault:"12"`
	SpoolMaxEvents   int    `env:"SPOOL_MAX_EVENTS" envDefault:"10000"`
}

// Parse parses the env variables defined in Cnf tags to Cnf struct pointer
func Parse() (*Cnf, error) {
	cnf := Cnf{}
	if err := env.Parse(&cnf); err != nil {
		return nil, err
	}
	if err := cnf.Validate(); err != nil {
		return nil, err
	}
	return &cnf, nil
}

// Validate checks the configuration. Error messages never contain secret values.
func (c *Cnf) Validate() error {
	var errs []error
	if len(c.WebhookSecret) < minWebhookSecretLen || !webhookSecretRe.MatchString(c.WebhookSecret) {
		errs = append(errs, fmt.Errorf("WEBHOOK_SECRET must be at least %d characters of [A-Za-z0-9_-]", minWebhookSecretLen))
	}
	if strings.TrimSpace(c.FFIToken) == "" {
		errs = append(errs, errors.New("FFI_TOKEN is required"))
	}
	if err := checkURL(c.FFIURL); err != nil {
		errs = append(errs, fmt.Errorf("FFI_URL: %w", err))
	}
	if c.RegisterWebhook {
		if strings.TrimSpace(c.MonobankAPIToken) == "" {
			errs = append(errs, errors.New("MONOBANK_API_TOKEN is required when MONO_REGISTER_WEBHOOK=true"))
		}
		if err := checkURL(c.FBSHost); err != nil {
			errs = append(errs, fmt.Errorf("FBS_HOST: %w", err))
		} else if !strings.HasPrefix(c.FBSHost, "https://") {
			errs = append(errs, errors.New("FBS_HOST must use https when registering the webhook"))
		}
	}
	if c.SpoolDir == "" {
		errs = append(errs, errors.New("SPOOL_DIR is required"))
	}
	if c.SpoolMaxAttempts < 1 || c.SpoolMaxEvents < 1 {
		errs = append(errs, errors.New("SPOOL_MAX_ATTEMPTS and SPOOL_MAX_EVENTS must be positive"))
	}
	return errors.Join(errs...)
}

// WebhookURL is the public webhook URL. It contains the secret: never log it.
func (c *Cnf) WebhookURL() string {
	return strings.TrimRight(c.FBSHost, "/") + "/webhook/" + c.WebhookSecret
}

func checkURL(s string) error {
	if s != strings.TrimSpace(s) || strings.ContainsAny(s, `"'`) {
		return errors.New("must not contain quotes or surrounding whitespace")
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("must be an absolute http(s) URL")
	}
	if u.User != nil {
		return errors.New("must not contain credentials")
	}
	return nil
}
