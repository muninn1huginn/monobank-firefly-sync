package fireflyiii

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/rs/zerolog/log"
)

// mappingPrefix marks a Firefly III asset account as the destination of a
// Monobank account. A note line must be exactly "fbs.monobank:<account id>".
const mappingPrefix = "fbs.monobank:"

var monoAccountIDRe = regexp.MustCompile(`^[A-Za-z0-9_\-+/=]{1,128}$`)

// mappedAccount is a Firefly III asset account bound to a bank account
type mappedAccount struct {
	ID           string
	Name         string
	CurrencyCode string
	IBAN         string
	Active       bool
}

// accountIndex resolves bank account ids to Firefly III accounts
type accountIndex struct {
	byBankID  map[string]mappedAccount
	ambiguous map[string][]string // bank id -> Firefly account ids claiming it
	byIBAN    map[string]mappedAccount
}

// parseMapping extracts the bank account id from account notes.
// It returns ("", nil) when the notes contain no mapping at all.
func parseMapping(notes string) (string, error) {
	var found []string
	for _, line := range strings.Split(notes, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "fbs.") {
			continue
		}
		id, ok := strings.CutPrefix(line, mappingPrefix)
		if !ok {
			return "", fmt.Errorf("unsupported mapping %q, expected %s<account id>", truncate(line, 64), mappingPrefix)
		}
		id = strings.TrimSpace(id)
		if !monoAccountIDRe.MatchString(id) {
			return "", fmt.Errorf("malformed monobank account id in mapping %q", truncate(line, 64))
		}
		found = append(found, id)
	}
	switch len(found) {
	case 0:
		return "", nil
	case 1:
		return found[0], nil
	default:
		return "", fmt.Errorf("multiple %s mappings on one account", mappingPrefix)
	}
}

// newAccountIndex builds the index from asset accounts. Accounts with
// malformed notes are skipped with a warning; bank ids claimed by several
// accounts are recorded as ambiguous and never resolved.
func newAccountIndex(list []account) *accountIndex {
	idx := &accountIndex{
		byBankID:  map[string]mappedAccount{},
		ambiguous: map[string][]string{},
		byIBAN:    map[string]mappedAccount{},
	}
	for _, a := range list {
		if a.Attributes.Type != "" && a.Attributes.Type != "asset" {
			continue
		}
		bankID, err := parseMapping(a.Attributes.Notes)
		if err != nil {
			log.Warn().Err(err).Str("firefly_account_id", a.ID).Msg("Ignoring account with invalid mapping")
			continue
		}
		if bankID == "" {
			continue
		}
		m := mappedAccount{
			ID:           a.ID,
			Name:         a.Attributes.Name,
			CurrencyCode: strings.ToUpper(strings.TrimSpace(a.Attributes.CurrencyCode)),
			IBAN:         normalizeIBAN(a.Attributes.IBAN),
			Active:       a.Attributes.Active == nil || *a.Attributes.Active,
		}
		if ids, ok := idx.ambiguous[bankID]; ok {
			idx.ambiguous[bankID] = append(ids, m.ID)
			continue
		}
		if prev, ok := idx.byBankID[bankID]; ok {
			idx.ambiguous[bankID] = []string{prev.ID, m.ID}
			delete(idx.byBankID, bankID)
			continue
		}
		idx.byBankID[bankID] = m
	}
	// IBAN index only covers unambiguous mappings; duplicated IBANs are dropped
	dupIBAN := map[string]bool{}
	for _, m := range idx.byBankID {
		if m.IBAN == "" {
			continue
		}
		if _, ok := idx.byIBAN[m.IBAN]; ok {
			dupIBAN[m.IBAN] = true
		}
		idx.byIBAN[m.IBAN] = m
	}
	for iban := range dupIBAN {
		delete(idx.byIBAN, iban)
	}
	for id, ids := range idx.ambiguous {
		sort.Strings(ids)
		log.Warn().Str("monobank_account", id).Strs("firefly_account_ids", ids).Msg("Ambiguous account mapping")
	}
	return idx
}

// lookup returns the account mapped to bankID
func (idx *accountIndex) lookup(bankID string) (mappedAccount, error) {
	if ids, ok := idx.ambiguous[bankID]; ok {
		return mappedAccount{}, fmt.Errorf("%w: monobank account %s is mapped by Firefly accounts %s",
			ErrMappingAmbiguous, bankID, strings.Join(ids, ", "))
	}
	m, ok := idx.byBankID[bankID]
	if !ok {
		return mappedAccount{}, fmt.Errorf("%w: add note %q to the Firefly III asset account",
			ErrMappingNotFound, mappingPrefix+bankID)
	}
	if !m.Active {
		return mappedAccount{}, fmt.Errorf("%w: Firefly account %s mapped to %s is inactive", ErrMappingInactive, m.ID, bankID)
	}
	return m, nil
}

func normalizeIBAN(s string) string {
	return strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(s), " ", ""))
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	// Do not split a multi-byte rune
	for n > 0 && n < len(s) && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n] + "…"
}
