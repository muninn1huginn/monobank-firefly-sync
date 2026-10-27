package fireflyiii

import (
	"errors"
	"strings"
	"testing"
)

func TestParseMapping(t *testing.T) {
	cases := []struct {
		notes   string
		want    string
		wantErr bool
	}{
		{"", "", false},
		{"just a note", "", false},
		{"fbs.monobank:abcDEF_12-3", "abcDEF_12-3", false},
		{"Main card\n  fbs.monobank:abc123  \nother", "abc123", false},
		{"fbs.monobank:abc\r\n", "abc", false},
		{"fbs.monobank:", "", true},
		{"fbs.monobank", "", true},
		{"fbs.", "", true},
		{"fbs.privat:abc", "", true},
		{"fbs.monobank:abc def", "", true},
		{"fbs.monobank:abc:def", "", true},
		{"fbs.monobank:" + strings.Repeat("a", 200), "", true},
		{"fbs.monobank:abc\nfbs.monobank:def", "", true},
		{"text fbs.monobank:abc", "", false}, // must be on its own line
	}
	for _, c := range cases {
		got, err := parseMapping(c.notes)
		if (err != nil) != c.wantErr || got != c.want {
			t.Errorf("parseMapping(%q) = %q, %v; want %q, err=%v", c.notes, got, err, c.want, c.wantErr)
		}
	}
}

func TestAccountIndex(t *testing.T) {
	inactive := false
	expense := assetAccount("9", "Shop", "UAH", "", "fbs.monobank:expenseAcc")
	expense.Attributes.Type = "expense"
	off := assetAccount("8", "Old", "UAH", "", "fbs.monobank:offAcc")
	off.Attributes.Active = &inactive
	idx := newAccountIndex([]account{
		assetAccount("1", "Mono", "UAH", "ua00 1", "fbs.monobank:acc1"),
		assetAccount("2", "Dup A", "UAH", "", "fbs.monobank:dup"),
		assetAccount("3", "Dup B", "UAH", "", "fbs.monobank:dup"),
		assetAccount("4", "Dup C", "UAH", "", "fbs.monobank:dup"),
		assetAccount("5", "Broken", "UAH", "", "fbs.monobank:bad id"),
		assetAccount("6", "Unmapped", "UAH", "", "nothing"),
		expense,
		off,
	})

	m, err := idx.lookup("acc1")
	if err != nil || m.ID != "1" || m.IBAN != "UA001" {
		t.Fatalf("lookup acc1: %+v %v", m, err)
	}
	if _, ok := idx.byIBAN["UA001"]; !ok {
		t.Error("IBAN index missing")
	}
	_, err = idx.lookup("dup")
	if !errors.Is(err, ErrMappingAmbiguous) || !strings.Contains(err.Error(), "2, 3, 4") {
		t.Errorf("ambiguous: %v", err)
	}
	if _, err := idx.lookup("missing"); !errors.Is(err, ErrMappingNotFound) || !strings.Contains(err.Error(), "fbs.monobank:missing") {
		t.Errorf("missing: %v", err)
	}
	if _, err := idx.lookup("expenseAcc"); !errors.Is(err, ErrMappingNotFound) {
		t.Errorf("non-asset accounts must not be mapped: %v", err)
	}
	if _, err := idx.lookup("offAcc"); !errors.Is(err, ErrMappingInactive) {
		t.Errorf("inactive: %v", err)
	}
	// A prefix of a mapped id must not match
	if _, err := idx.lookup("acc"); !errors.Is(err, ErrMappingNotFound) {
		t.Errorf("prefix matched: %v", err)
	}
}

func TestTruncateKeepsUTF8(t *testing.T) {
	s := truncate(strings.Repeat("ї", 10), 5)
	if !strings.HasSuffix(s, "…") || strings.ContainsRune(s, '�') {
		t.Errorf("bad truncate %q", s)
	}
}
