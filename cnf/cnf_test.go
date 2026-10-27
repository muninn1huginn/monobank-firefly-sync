package cnf

import (
	"strings"
	"testing"
	"time"
)

const goodSecret = "abcdefghijklmnopqrstuvwxyz012345"

func valid() Cnf {
	return Cnf{
		WebhookSecret: goodSecret, FFIToken: "tok", FFIURL: "http://10.0.0.1:8080",
		SpoolDir: "/data/spool", SpoolMaxAttempts: 1, SpoolMaxEvents: 1,
		PollInterval: time.Hour, BackfillDays: 90, PollLookback: 72 * time.Hour,
	}
}

func TestValidate(t *testing.T) {
	c := valid()
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*Cnf){
		"short secret":       func(c *Cnf) { c.WebhookSecret = "short" },
		"bad secret chars":   func(c *Cnf) { c.WebhookSecret = goodSecret + "/.." },
		"no token":           func(c *Cnf) { c.FFIToken = "" },
		"quoted url":         func(c *Cnf) { c.FFIURL = `"http://x"` },
		"placeholder url":    func(c *Cnf) { c.FFIURL = "Your firefly installation URL" },
		"register no token":  func(c *Cnf) { c.RegisterWebhook = true; c.FBSHost = "https://x" },
		"register http host": func(c *Cnf) { c.RegisterWebhook = true; c.MonobankAPIToken = "t"; c.FBSHost = "http://x" },
		"no spool":           func(c *Cnf) { c.SpoolDir = "" },
		"poll too often":     func(c *Cnf) { c.PollInterval = time.Minute },
		"negative backfill":  func(c *Cnf) { c.BackfillDays = -1 },
		"backfill too long":  func(c *Cnf) { c.BackfillDays = 400 },
		"short lookback":     func(c *Cnf) { c.PollLookback = time.Minute },
	}
	for name, mut := range cases {
		c := valid()
		mut(&c)
		err := c.Validate()
		if err == nil {
			t.Errorf("%s: expected error", name)
			continue
		}
		if strings.Contains(err.Error(), goodSecret) {
			t.Errorf("%s: error leaks secret", name)
		}
	}
	c = valid()
	c.RegisterWebhook, c.MonobankAPIToken, c.FBSHost = true, "t", "https://sync.example/"
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if !c.PollingEnabled() {
		t.Fatal("polling should be enabled with a token and an interval")
	}
	c.PollInterval = 0
	if err := c.Validate(); err != nil || c.PollingEnabled() {
		t.Fatalf("interval 0 must disable polling: %v", err)
	}
	if got := c.WebhookURL(); got != "https://sync.example/webhook/"+goodSecret {
		t.Fatalf("webhook url %q", got)
	}
}
