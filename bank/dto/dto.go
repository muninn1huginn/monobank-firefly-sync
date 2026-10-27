package dto

import "time"

// TransactionDTO is a bank-agnostic transaction. It is persisted to the
// durable spool as JSON, so field tags must stay backwards compatible.
type TransactionDTO struct {
	AccountID   string                    `json:"account_id"`
	Transaction TransactionDTOTransaction `json:"transaction"`
}

type TransactionDTOTransaction struct {
	ID string `json:"id"`
	// Amount in the account currency, minor units, signed (negative = outflow)
	Amount int64 `json:"amount"`
	// OperationAmount in the operation currency, minor units, signed
	OperationAmount int64     `json:"operation_amount"`
	Comment         string    `json:"comment"`
	Time            time.Time `json:"time"`
	MCC             int32     `json:"mcc"`
	Description     string    `json:"description"`
	// CurrencyCode ISO 4217 numeric code reported by the bank
	CurrencyCode  int32  `json:"currency_code"`
	Hold          bool   `json:"hold"`
	CounterIban   string `json:"counter_iban"`
	CounterName   string `json:"counter_name"`
	CounterEdrpou string `json:"counter_edrpou"`
}

// ExternalID is the stable idempotency key of a transaction in the destination.
// Format: <account id>:<bank transaction id>
func (t *TransactionDTO) ExternalID() string {
	return t.AccountID + ":" + t.Transaction.ID
}
