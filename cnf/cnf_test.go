package cnf

import (
	"strings"
	"testing"
)

const goodSecret = "abcdefghijklmnopqrstuvwxyz012345"

func valid() Cnf {
	return Cnf{
		WebhookSecret: goodSecret, FFIToken: "tok", FFIURL: "http://10.0.0.1:8080",
		SpoolDir: "/data/spool", SpoolMaxAttempts: 1, SpoolMaxEvents: 1,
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
	if got := c.WebhookURL(); got != "https://sync.example/webhook/"+goodSecret {
		t.Fatalf("webhook url %q", got)
	}
}
