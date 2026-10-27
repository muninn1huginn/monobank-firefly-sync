package fireflyiii

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/rmg/iso4217"
	"github.com/muninn1huginn/monobank-firefly-sync/bank/dto"
)

const (
	fbsTag                 = "firefly-iii-bank-sync"
	defaultDescription     = "Monobank transaction"
	maxDescriptionBytes    = 1000
	maxCounterpartyBytes   = 255
	duplicateHashErrorText = "Duplicate of transaction"
)

const (
	typeWithdrawal = "withdrawal"
	typeDeposit    = "deposit"
	typeTransfer   = "transfer"
)

// transactionStore is the POST /api/v1/transactions request body
type transactionStore struct {
	ErrorIfDuplicateHash bool               `json:"error_if_duplicate_hash"`
	ApplyRules           bool               `json:"apply_rules"`
	FireWebhooks         bool               `json:"fire_webhooks"`
	Transactions         []transactionSplit `json:"transactions"`
}

type transactionSplit struct {
	Type                string   `json:"type"`
	Date                string   `json:"date"`
	Amount              string   `json:"amount"`
	Description         string   `json:"description"`
	CurrencyCode        string   `json:"currency_code,omitempty"`
	ForeignAmount       string   `json:"foreign_amount,omitempty"`
	ForeignCurrencyCode string   `json:"foreign_currency_code,omitempty"`
	SourceID            string   `json:"source_id,omitempty"`
	SourceName          string   `json:"source_name,omitempty"`
	DestinationID       string   `json:"destination_id,omitempty"`
	DestinationName     string   `json:"destination_name,omitempty"`
	Notes               string   `json:"notes,omitempty"`
	Tags                []string `json:"tags"`
	ExternalID          string   `json:"external_id"`
}

// plan is the decision taken for one bank event
type plan struct {
	// skipReason is set when no Firefly transaction must be created
	skipReason string
	store      *transactionStore
}

// buildTransaction maps a bank event onto a Firefly III transaction.
// It is pure; every error it returns is permanent.
//
// Semantics:
//   - amount < 0 is a withdrawal from the mapped asset account, amount > 0 a deposit.
//   - When counterIban equals the IBAN of another mapped asset account in the
//     same currency, the event is one leg of a transfer between own accounts:
//     the outgoing leg creates a transfer, the incoming leg is skipped because
//     the sending account records it. Monobank only reports counterIban for
//     FOP accounts, so card-to-card transfers remain withdrawal/deposit pairs.
//   - The counterparty is the bank-reported counterName or merchant
//     description; when neither is known Firefly III uses its cash account.
//   - Zero amounts are skipped.
func buildTransaction(t *dto.TransactionDTO, src mappedAccount, idx *accountIndex) (plan, error) {
	tr := &t.Transaction
	if t.AccountID == "" || tr.ID == "" {
		return plan{}, fmt.Errorf("%w: missing account or transaction id", ErrInvalidEvent)
	}
	if tr.Time.IsZero() {
		return plan{}, fmt.Errorf("%w: missing transaction time", ErrInvalidEvent)
	}
	if tr.Amount == 0 {
		return plan{skipReason: "zero amount"}, nil
	}
	if tr.Amount == math.MinInt64 || tr.OperationAmount == math.MinInt64 {
		return plan{}, fmt.Errorf("%w: amount out of range", ErrInvalidEvent)
	}

	accountCurrency := src.CurrencyCode
	accountCode, accountMinor := iso4217.ByName(accountCurrency)
	if accountCode == 0 {
		return plan{}, fmt.Errorf("%w: Firefly account %s has unsupported currency %q", ErrInvalidEvent, src.ID, accountCurrency)
	}

	split := transactionSplit{
		Date:         tr.Time.UTC().Format(time.RFC3339),
		Amount:       formatMinor(abs(tr.Amount), accountMinor),
		Description:  truncate(firstNonEmpty(tr.Description, defaultDescription), maxDescriptionBytes),
		CurrencyCode: accountCurrency,
		Tags:         []string{fbsTag},
		ExternalID:   t.ExternalID(),
	}

	var currencyNote string
	bankCurrency, bankMinor := iso4217.ByCode(int(tr.CurrencyCode))
	if int(tr.CurrencyCode) != accountCode {
		// Monobank documents currencyCode as the account currency, but in
		// practice it is the currency of operationAmount. A different code
		// with a different operation amount is a foreign currency operation;
		// a different code with equal amounts means the mapping points to a
		// Firefly account in the wrong currency.
		if tr.OperationAmount == 0 || tr.OperationAmount == tr.Amount {
			return plan{}, fmt.Errorf("%w: currency mismatch: Firefly account %s is %s, monobank reports currency code %d",
				ErrInvalidEvent, src.ID, accountCurrency, tr.CurrencyCode)
		}
		if bankCurrency == "" {
			currencyNote = fmt.Sprintf("Unsupported operation currency code %d, operation amount %d minor units",
				tr.CurrencyCode, tr.OperationAmount)
		} else {
			split.ForeignAmount = formatMinor(abs(tr.OperationAmount), bankMinor)
			split.ForeignCurrencyCode = bankCurrency
		}
	}

	counterparty := truncate(strings.TrimSpace(firstNonEmpty(tr.CounterName, tr.Description)), maxCounterpartyBytes)

	if own, ok := ownCounterAccount(tr.CounterIban, src, idx); ok {
		if tr.Amount > 0 {
			return plan{skipReason: "incoming leg of transfer from own account " + own.ID + ", recorded by the sending account"}, nil
		}
		split.Type = typeTransfer
		split.SourceID = src.ID
		split.DestinationID = own.ID
	} else if tr.Amount < 0 {
		split.Type = typeWithdrawal
		split.SourceID = src.ID
		split.DestinationName = counterparty
	} else {
		split.Type = typeDeposit
		split.DestinationID = src.ID
		split.SourceName = counterparty
	}

	split.Notes = buildNotes(t, currencyNote)

	return plan{store: &transactionStore{
		ErrorIfDuplicateHash: true,
		ApplyRules:           true,
		FireWebhooks:         true,
		Transactions:         []transactionSplit{split},
	}}, nil
}

// ownCounterAccount finds another mapped account matching the counter IBAN
// and sharing the source currency, i.e. a transfer Firefly can represent
// without knowing the destination amount.
func ownCounterAccount(counterIBAN string, src mappedAccount, idx *accountIndex) (mappedAccount, bool) {
	iban := normalizeIBAN(counterIBAN)
	if iban == "" || idx == nil {
		return mappedAccount{}, false
	}
	own, ok := idx.byIBAN[iban]
	if !ok || own.ID == src.ID || !own.Active || own.CurrencyCode != src.CurrencyCode {
		return mappedAccount{}, false
	}
	return own, true
}

func buildNotes(t *dto.TransactionDTO, extra string) string {
	tr := &t.Transaction
	var b strings.Builder
	add := func(k, v string) {
		if v != "" {
			fmt.Fprintf(&b, "%s: %s\n", k, v)
		}
	}
	add("Monobank account", t.AccountID)
	add("Monobank transaction", tr.ID)
	if tr.MCC != 0 {
		add("MCC", strconv.Itoa(int(tr.MCC)))
	}
	add("Description", tr.Description)
	add("Comment", tr.Comment)
	add("Counter name", tr.CounterName)
	add("Counter IBAN", tr.CounterIban)
	add("Counter EDRPOU", tr.CounterEdrpou)
	if tr.Hold {
		add("Hold", "true (authorization, amount may change on settlement)")
	}
	add("Note", extra)
	return strings.TrimRight(b.String(), "\n")
}

// formatMinor renders minor units as a decimal string without floating point
func formatMinor(v int64, decimals int) string {
	if decimals <= 0 {
		return strconv.FormatInt(v, 10)
	}
	s := strconv.FormatInt(v, 10)
	if len(s) <= decimals {
		s = strings.Repeat("0", decimals-len(s)+1) + s
	}
	return s[:len(s)-decimals] + "." + s[len(s)-decimals:]
}

func abs(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// Firefly III API response models

type accountsResponse struct {
	Data []account `json:"data"`
	Meta struct {
		Pagination struct {
			CurrentPage int `json:"current_page"`
			TotalPages  int `json:"total_pages"`
		} `json:"pagination"`
	} `json:"meta"`
}

type account struct {
	ID         string       `json:"id"`
	Attributes accountAttrs `json:"attributes"`
}

type accountAttrs struct {
	Name         string `json:"name"`
	Type         string `json:"type"`
	Active       *bool  `json:"active"`
	Notes        string `json:"notes"`
	IBAN         string `json:"iban"`
	CurrencyCode string `json:"currency_code"`
}

type searchResponse struct {
	Data []struct {
		ID         string `json:"id"`
		Attributes struct {
			Transactions []struct {
				ExternalID string `json:"external_id"`
			} `json:"transactions"`
		} `json:"attributes"`
	} `json:"data"`
}
