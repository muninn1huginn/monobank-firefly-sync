package fireflyiii

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/muninn1huginn/monobank-firefly-sync/bank/dto"
)

var (
	uahCard = mappedAccount{ID: "1", Name: "Mono UAH", CurrencyCode: "UAH", IBAN: "UA000000000000000000000000001", Active: true}
	uahFOP  = mappedAccount{ID: "2", Name: "Mono FOP", CurrencyCode: "UAH", IBAN: "UA000000000000000000000000002", Active: true}
	usdCard = mappedAccount{ID: "3", Name: "Mono USD", CurrencyCode: "USD", IBAN: "UA000000000000000000000000003", Active: true}
)

func testIndex() *accountIndex {
	return &accountIndex{
		byBankID: map[string]mappedAccount{"accUAH": uahCard, "accFOP": uahFOP, "accUSD": usdCard},
		byIBAN:   map[string]mappedAccount{uahCard.IBAN: uahCard, uahFOP.IBAN: uahFOP, usdCard.IBAN: usdCard},
	}
}

func event(amount int64) *dto.TransactionDTO {
	return &dto.TransactionDTO{
		AccountID: "accUAH",
		Transaction: dto.TransactionDTOTransaction{
			ID:              "ZuHWzqkKGVo=",
			Amount:          amount,
			OperationAmount: amount,
			CurrencyCode:    980,
			Time:            time.Unix(1700000000, 0),
			Description:     "Сільпо",
			MCC:             5411,
		},
	}
}

func split(t *testing.T, p plan) transactionSplit {
	t.Helper()
	if p.store == nil || len(p.store.Transactions) != 1 {
		t.Fatalf("expected one split, got plan %+v", p)
	}
	return p.store.Transactions[0]
}

func TestFormatMinor(t *testing.T) {
	cases := []struct {
		v    int64
		dec  int
		want string
	}{
		{0, 2, "0.00"}, {1, 2, "0.01"}, {99, 2, "0.99"}, {100, 2, "1.00"}, {12345, 2, "123.45"},
		{1, 0, "1"}, {1500, 0, "1500"}, {1, 3, "0.001"}, {12345, 3, "12.345"},
		{math.MaxInt64, 2, "92233720368547758.07"},
	}
	for _, c := range cases {
		if got := formatMinor(c.v, c.dec); got != c.want {
			t.Errorf("formatMinor(%d,%d)=%q want %q", c.v, c.dec, got, c.want)
		}
	}
}

func TestBuildWithdrawal(t *testing.T) {
	p, err := buildTransaction(event(-95050), uahCard, testIndex())
	if err != nil {
		t.Fatal(err)
	}
	s := split(t, p)
	if s.Type != typeWithdrawal || s.Amount != "950.50" || s.CurrencyCode != "UAH" {
		t.Errorf("unexpected split %+v", s)
	}
	if s.SourceID != "1" || s.DestinationName != "Сільпо" || s.DestinationID != "" || s.SourceName != "" {
		t.Errorf("unexpected accounts %+v", s)
	}
	if s.ForeignAmount != "" || s.ForeignCurrencyCode != "" {
		t.Errorf("unexpected foreign amount %+v", s)
	}
	if s.Date != "2023-11-14T22:13:20Z" {
		t.Errorf("date %q", s.Date)
	}
	if !p.store.ErrorIfDuplicateHash {
		t.Error("error_if_duplicate_hash must be enabled")
	}
	if !strings.Contains(s.Notes, "MCC: 5411") || !strings.Contains(s.Notes, "Monobank transaction: ZuHWzqkKGVo=") {
		t.Errorf("notes %q", s.Notes)
	}
}

func TestBuildDeposit(t *testing.T) {
	e := event(250000)
	e.Transaction.CounterName = "ТОВ Роботодавець"
	e.Transaction.Description = "Зарплата"
	p, err := buildTransaction(e, uahCard, testIndex())
	if err != nil {
		t.Fatal(err)
	}
	s := split(t, p)
	if s.Type != typeDeposit || s.Amount != "2500.00" || s.DestinationID != "1" || s.SourceName != "ТОВ Роботодавець" || s.SourceID != "" {
		t.Errorf("unexpected split %+v", s)
	}
}

func TestBuildNoCounterpartyUsesCash(t *testing.T) {
	e := event(-100)
	e.Transaction.Description = ""
	p, err := buildTransaction(e, uahCard, testIndex())
	if err != nil {
		t.Fatal(err)
	}
	s := split(t, p)
	if s.DestinationName != "" || s.DestinationID != "" {
		t.Errorf("counterparty must not be invented: %+v", s)
	}
	if s.Description != defaultDescription {
		t.Errorf("description %q", s.Description)
	}
}

func TestBuildZeroSkipped(t *testing.T) {
	p, err := buildTransaction(event(0), uahCard, testIndex())
	if err != nil || p.skipReason == "" || p.store != nil {
		t.Fatalf("zero amount must be skipped, got %+v %v", p, err)
	}
}

func TestBuildRejectsInvalid(t *testing.T) {
	cases := map[string]func(*dto.TransactionDTO){
		"no id":       func(e *dto.TransactionDTO) { e.Transaction.ID = "" },
		"no account":  func(e *dto.TransactionDTO) { e.AccountID = "" },
		"no time":     func(e *dto.TransactionDTO) { e.Transaction.Time = time.Time{} },
		"min int":     func(e *dto.TransactionDTO) { e.Transaction.Amount = math.MinInt64 },
		"op min int":  func(e *dto.TransactionDTO) { e.Transaction.OperationAmount = math.MinInt64 },
		"currency mm": func(e *dto.TransactionDTO) { e.Transaction.CurrencyCode = 840 }, // same amounts, other currency
	}
	for name, mut := range cases {
		e := event(-100)
		mut(e)
		if _, err := buildTransaction(e, uahCard, testIndex()); !errors.Is(err, ErrInvalidEvent) {
			t.Errorf("%s: expected ErrInvalidEvent, got %v", name, err)
		}
	}
}

func TestBuildUnsupportedAccountCurrency(t *testing.T) {
	acc := uahCard
	acc.CurrencyCode = "XYZ"
	if _, err := buildTransaction(event(-100), acc, testIndex()); !errors.Is(err, ErrInvalidEvent) {
		t.Fatalf("expected error, got %v", err)
	}
}

func TestBuildForeignCurrency(t *testing.T) {
	// 10.00 USD purchase charged as 412.34 UAH
	e := event(-41234)
	e.Transaction.OperationAmount = -1000
	e.Transaction.CurrencyCode = 840
	p, err := buildTransaction(e, uahCard, testIndex())
	if err != nil {
		t.Fatal(err)
	}
	s := split(t, p)
	if s.Amount != "412.34" || s.CurrencyCode != "UAH" || s.ForeignAmount != "10.00" || s.ForeignCurrencyCode != "USD" {
		t.Errorf("unexpected split %+v", s)
	}
}

func TestBuildForeignZeroDecimalCurrency(t *testing.T) {
	// JPY has no minor units
	e := event(-28000)
	e.Transaction.OperationAmount = -1000
	e.Transaction.CurrencyCode = 392
	p, err := buildTransaction(e, uahCard, testIndex())
	if err != nil {
		t.Fatal(err)
	}
	if s := split(t, p); s.ForeignAmount != "1000" || s.ForeignCurrencyCode != "JPY" {
		t.Errorf("unexpected split %+v", s)
	}
}

func TestBuildUnknownForeignCurrency(t *testing.T) {
	e := event(-5000)
	e.Transaction.OperationAmount = -123
	e.Transaction.CurrencyCode = 1 // not an ISO 4217 code
	p, err := buildTransaction(e, uahCard, testIndex())
	if err != nil {
		t.Fatal(err)
	}
	s := split(t, p)
	if s.ForeignAmount != "" || s.Amount != "50.00" || !strings.Contains(s.Notes, "Unsupported operation currency code 1") {
		t.Errorf("unexpected split %+v", s)
	}
}

func TestBuildTransferOutgoing(t *testing.T) {
	e := event(-100000)
	e.AccountID = "accFOP"
	e.Transaction.CounterIban = "ua00 0000 0000 0000 0000 0000 0000 1" // spaces/lowercase normalized
	p, err := buildTransaction(e, uahFOP, testIndex())
	if err != nil {
		t.Fatal(err)
	}
	s := split(t, p)
	if s.Type != typeTransfer || s.SourceID != "2" || s.DestinationID != "1" || s.DestinationName != "" {
		t.Errorf("unexpected split %+v", s)
	}
}

func TestBuildTransferIncomingSkipped(t *testing.T) {
	e := event(100000)
	e.Transaction.CounterIban = uahFOP.IBAN
	p, err := buildTransaction(e, uahCard, testIndex())
	if err != nil || p.store != nil || !strings.Contains(p.skipReason, "transfer") {
		t.Fatalf("incoming own transfer leg must be skipped, got %+v %v", p, err)
	}
}

func TestBuildTransferLimitations(t *testing.T) {
	// Unknown IBAN: plain withdrawal, no invented own account
	e := event(-100)
	e.Transaction.CounterIban = "UA999999999999999999999999999"
	e.Transaction.CounterName = "Third party"
	p, _ := buildTransaction(e, uahCard, testIndex())
	if s := split(t, p); s.Type != typeWithdrawal || s.DestinationName != "Third party" {
		t.Errorf("unknown IBAN: %+v", s)
	}
	// Own account in another currency: Firefly cannot book the destination amount
	e = event(-100)
	e.Transaction.CounterIban = usdCard.IBAN
	p, _ = buildTransaction(e, uahCard, testIndex())
	if s := split(t, p); s.Type != typeWithdrawal {
		t.Errorf("cross currency: %+v", s)
	}
	// Card-to-card transfers carry no counterIban and stay withdrawal/deposit
	p, _ = buildTransaction(event(500), uahCard, testIndex())
	if s := split(t, p); s.Type != typeDeposit {
		t.Errorf("no IBAN: %+v", s)
	}
	// Self IBAN is not a transfer
	e = event(-100)
	e.Transaction.CounterIban = uahCard.IBAN
	p, _ = buildTransaction(e, uahCard, testIndex())
	if s := split(t, p); s.Type != typeWithdrawal {
		t.Errorf("self IBAN: %+v", s)
	}
}

func TestExternalIDStableAndPayloadDeterministic(t *testing.T) {
	e := event(-100)
	if got := e.ExternalID(); got != "accUAH:ZuHWzqkKGVo=" {
		t.Fatalf("external id %q", got)
	}
	p1, _ := buildTransaction(event(-100), uahCard, testIndex())
	p2, _ := buildTransaction(event(-100), uahCard, testIndex())
	b1, _ := json.Marshal(p1.store)
	b2, _ := json.Marshal(p2.store)
	if string(b1) != string(b2) {
		t.Fatal("payload must be deterministic so Firefly duplicate hash matches on retry")
	}
	if split(t, p1).ExternalID != "accUAH:ZuHWzqkKGVo=" {
		t.Fatal("external id not propagated")
	}
	// The same bank transaction id on another account must not collide
	other := event(-100)
	other.AccountID = "accFOP"
	if other.ExternalID() == e.ExternalID() {
		t.Fatal("external id must include the account")
	}
}

func TestBuildHoldNoted(t *testing.T) {
	e := event(-100)
	e.Transaction.Hold = true
	p, _ := buildTransaction(e, uahCard, testIndex())
	if !strings.Contains(split(t, p).Notes, "Hold: true") {
		t.Error("hold must be noted")
	}
}
