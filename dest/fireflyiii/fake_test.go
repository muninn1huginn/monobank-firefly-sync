package fireflyiii

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const testToken = "test-token-SECRET-value"

// fakeFirefly is an in-memory Firefly III API good enough for the client
type fakeFirefly struct {
	t *testing.T

	mu       sync.Mutex
	accounts []account
	pageSize int
	stored   []transactionStore // successfully created transactions
	nextID   int

	accountCalls int
	searchCalls  int
	postCalls    int

	// postStatus overrides the response of POST /transactions (after storing when storeOnFailure)
	postStatus     int
	postBody       string
	storeOnFailure bool
	searchStatus   int
	accountsStatus int
	// errorIfDuplicateHash emulation by comparing payloads
	hashes map[string]int
}

func newFakeFirefly(t *testing.T, accounts ...account) (*fakeFirefly, *httptest.Server) {
	f := &fakeFirefly{t: t, accounts: accounts, pageSize: 2, nextID: 100, hashes: map[string]int{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeFirefly) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+testToken {
		http.Error(w, `{"message":"Unauthenticated."}`, http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/about":
		fmt.Fprint(w, `{"data":{"version":"6.7.9"}}`)
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/accounts":
		f.accountCalls++
		if f.accountsStatus != 0 {
			w.WriteHeader(f.accountsStatus)
			return
		}
		if r.URL.Query().Get("type") != "asset" {
			f.t.Errorf("accounts requested without type=asset")
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if page < 1 {
			page = 1
		}
		total := (len(f.accounts) + f.pageSize - 1) / f.pageSize
		if total == 0 {
			total = 1
		}
		var data []account
		for i := (page - 1) * f.pageSize; i < page*f.pageSize && i < len(f.accounts); i++ {
			data = append(data, f.accounts[i])
		}
		resp := accountsResponse{Data: data}
		resp.Meta.Pagination.CurrentPage = page
		resp.Meta.Pagination.TotalPages = total
		_ = json.NewEncoder(w).Encode(resp)
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/search/transactions":
		f.searchCalls++
		if f.searchStatus != 0 {
			w.WriteHeader(f.searchStatus)
			return
		}
		q := r.URL.Query().Get("query")
		want, ok := strings.CutPrefix(q, `external_id_is:"`)
		want, ok2 := strings.CutSuffix(want, `"`)
		if !ok || !ok2 {
			f.t.Errorf("unexpected search query %q", q)
		}
		type split struct {
			ExternalID string `json:"external_id"`
		}
		type group struct {
			ID         string `json:"id"`
			Attributes struct {
				Transactions []split `json:"transactions"`
			} `json:"attributes"`
		}
		var out struct {
			Data []group `json:"data"`
		}
		for i, s := range f.stored {
			// emulate a "contains"-like false positive to verify exact matching
			if strings.Contains(s.Transactions[0].ExternalID, want) {
				g := group{ID: strconv.Itoa(100 + i)}
				g.Attributes.Transactions = []split{{ExternalID: s.Transactions[0].ExternalID}}
				out.Data = append(out.Data, g)
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/transactions":
		f.postCalls++
		body, _ := io.ReadAll(r.Body)
		var ts transactionStore
		if err := json.Unmarshal(body, &ts); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if ts.ErrorIfDuplicateHash {
			if id, ok := f.hashes[string(body)]; ok {
				w.WriteHeader(http.StatusUnprocessableEntity)
				fmt.Fprintf(w, `{"message":"Duplicate of transaction #%d.","errors":{"transactions.0.description":["Duplicate of transaction #%d."]}}`, id, id)
				return
			}
		}
		if f.postStatus != 0 && !f.storeOnFailure {
			w.WriteHeader(f.postStatus)
			fmt.Fprint(w, f.postBody)
			return
		}
		f.stored = append(f.stored, ts)
		f.nextID++
		f.hashes[string(body)] = f.nextID
		if f.postStatus != 0 {
			w.WriteHeader(f.postStatus)
			fmt.Fprint(w, f.postBody)
			return
		}
		fmt.Fprintf(w, `{"data":{"type":"transactions","id":"%d"}}`, f.nextID)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeFirefly) storedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.stored)
}

func assetAccount(id, name, currency, iban, notes string) account {
	active := true
	return account{ID: id, Attributes: accountAttrs{
		Name: name, Type: "asset", Active: &active, Notes: notes, IBAN: iban, CurrencyCode: currency,
	}}
}
