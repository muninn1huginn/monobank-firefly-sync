package mono

import (
	"errors"
	"fmt"
	"regexp"
	"time"
	"unicode/utf8"

	"github.com/muninn1huginn/monobank-firefly-sync/bank/dto"
)

const webhookTypeStatementItem = "StatementItem"

var (
	ErrInvalidPayload = errors.New("invalid monobank payload")

	// Monobank ids are short base64/base64url-like strings
	idRe = regexp.MustCompile(`^[A-Za-z0-9_\-+/=]{1,128}$`)

	// Transactions older than this are rejected as implausible
	minTransactionTime = time.Date(2017, 1, 1, 0, 0, 0, 0, time.UTC)
	// Clock skew tolerated for transaction timestamps in the future
	maxFutureSkew = 48 * time.Hour
)

// WebhookStatementItem according to https://api.monobank.ua/docs/#tag/Kliyentski-personalni-dani/paths/~1personal~1webhook/post
type WebhookStatementItem struct {
	TransactionType string `json:"type"`
	Data            struct {
		Account       string        `json:"account"`
		StatementItem StatementItem `json:"statementItem"`
	} `json:"data"`
}

// Validate checks the fields required to build a transaction
func (w *WebhookStatementItem) Validate(now time.Time) error {
	if w.TransactionType != webhookTypeStatementItem {
		return fmt.Errorf("%w: unsupported event type %q", ErrInvalidPayload, w.TransactionType)
	}
	return validateStatementItem(w.Data.Account, &w.Data.StatementItem, now)
}

func (w *WebhookStatementItem) ToTransactionDTO() *dto.TransactionDTO {
	return statementItemToDTO(w.Data.Account, &w.Data.StatementItem)
}

// validateStatementItem checks the fields required to build a transaction
func validateStatementItem(account string, si *StatementItem, now time.Time) error {
	if !idRe.MatchString(account) {
		return fmt.Errorf("%w: missing or malformed account id", ErrInvalidPayload)
	}
	if !idRe.MatchString(si.ID) {
		return fmt.Errorf("%w: missing or malformed transaction id", ErrInvalidPayload)
	}
	t := time.Unix(si.Time, 0)
	if t.Before(minTransactionTime) || t.After(now.Add(maxFutureSkew)) {
		return fmt.Errorf("%w: implausible transaction time %d", ErrInvalidPayload, si.Time)
	}
	if si.CurrencyCode <= 0 || si.CurrencyCode > 999 {
		return fmt.Errorf("%w: invalid currency code %d", ErrInvalidPayload, si.CurrencyCode)
	}
	for name, s := range map[string]string{
		"description": si.Description, "comment": si.Comment,
		"counterName": si.CounterName, "counterIban": si.CounterIban,
	} {
		if !utf8.ValidString(s) || len(s) > 4096 {
			return fmt.Errorf("%w: invalid %s", ErrInvalidPayload, name)
		}
	}
	return nil
}

func statementItemToDTO(account string, si *StatementItem) *dto.TransactionDTO {
	return &dto.TransactionDTO{
		AccountID: account,
		Transaction: dto.TransactionDTOTransaction{
			ID:              si.ID,
			Amount:          si.Amount,
			OperationAmount: si.OperationAmount,
			Comment:         si.Comment,
			Time:            time.Unix(si.Time, 0).UTC(),
			MCC:             si.MCC,
			Description:     si.Description,
			CurrencyCode:    si.CurrencyCode,
			Hold:            si.Hold,
			CounterIban:     si.CounterIban,
			CounterName:     si.CounterName,
			CounterEdrpou:   si.CounterEdrpou,
		}}
}

// StatementItem according to https://api.monobank.ua/docs/#tag/Kliyentski-personalni-dani/paths/~1personal~1statement~1{account}~1{from}~1{to}/get
type StatementItem struct {
	ID              string `json:"id"`
	Time            int64  `json:"time"`
	Description     string `json:"description"`
	MCC             int32  `json:"mcc"`
	OriginalMCC     int32  `json:"originalMcc"`
	Hold            bool   `json:"hold"`
	Amount          int64  `json:"amount"`
	OperationAmount int64  `json:"operationAmount"`
	CurrencyCode    int32  `json:"currencyCode"`
	CommissionRate  int64  `json:"commissionRate"`
	CashbackAmount  int64  `json:"cashbackAmount"`
	Balance         int64  `json:"balance"`
	Comment         string `json:"comment"`
	ReceiptID       string `json:"receiptId"`
	InvoiceID       string `json:"invoiceId"`
	CounterEdrpou   string `json:"counterEdrpou"`
	CounterIban     string `json:"counterIban"`
	CounterName     string `json:"counterName"`
}
