// Package sslcommerztest is a fake SSLCommerz for tests: the session,
// validation, transaction-query and refund APIs, in memory, behind an
// httptest.Server. Point sslcommerz.Config.BaseURL at Server.URL, then play
// the payer with Pay, Fail or Cancel and deliver what SSLCommerz would.
package sslcommerztest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msrsiddik/apicorex-paygate"
)

// Txn is one checkout the fake holds.
type Txn struct {
	TranID, SessionKey, ValID, BankTranID  string
	Amount                                 string // as sent, taka
	Status                                 string // UNATTEMPTED, VALID, FAILED, CANCELLED, PENDING
	CardType                               string
	SuccessURL, FailURL, CancelURL, IPNURL string
	Values                                 url.Values // the session request
	Risky                                  bool       // reported with risk_level 1
	Refunds                                []Refund
}

// Refund is one refund the fake took.
type Refund struct {
	RefID, TransID, Amount, Status string
}

// Server is the fake.
type Server struct {
	*httptest.Server
	StoreID, StorePassword string

	mu   sync.Mutex
	txns map[string]*Txn // by tran_id
	seq  int
	// Calls counts requests by path.
	Calls map[string]int
}

// New starts a fake with the given store credentials; closed with the test.
func New(t testing.TB, storeID, storePassword string) *Server {
	s := &Server{StoreID: storeID, StorePassword: storePassword, txns: map[string]*Txn{}, Calls: map[string]int{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

func (s *Server) next(prefix string) string {
	s.seq++
	return fmt.Sprintf("%s%06d", prefix, s.seq)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Calls[r.URL.Path]++
	v := r.Form
	if v.Get("store_id") != s.StoreID || v.Get("store_passwd") != s.StorePassword {
		switch r.URL.Path {
		case "/gwprocess/v4/api.php":
			writeJSON(w, map[string]string{"status": "FAILED", "failedreason": "Store Credential Error Or Store is De-active"})
		default:
			writeJSON(w, map[string]string{"APIConnect": "INVALID_REQUEST", "status": "INVALID_REQUEST"})
		}
		return
	}
	switch r.URL.Path {
	case "/gwprocess/v4/api.php":
		s.session(w, v)
	case "/validator/api/validationserverAPI.php":
		s.validate(w, v)
	case "/validator/api/merchantTransIDvalidationAPI.php":
		switch {
		case v.Get("refund_amount") != "":
			s.refund(w, v)
		case v.Get("refund_ref_id") != "":
			s.refundQuery(w, v)
		default:
			s.query(w, v)
		}
	case "/pay":
		// The gateway page: a payer's browser lands here.
		fmt.Fprintf(w, "<html><body>fake SSLCommerz checkout %s</body></html>", v.Get("session"))
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) session(w http.ResponseWriter, v url.Values) {
	for _, k := range []string{"total_amount", "currency", "tran_id", "success_url", "fail_url", "cancel_url",
		"cus_name", "cus_email", "cus_phone", "cus_add1", "cus_city", "cus_postcode", "cus_country", "shipping_method",
		"product_name", "product_category", "product_profile"} {
		if v.Get(k) == "" {
			writeJSON(w, map[string]string{"status": "FAILED", "failedreason": "missing " + k})
			return
		}
	}
	if amt, err := paygate.ParseTaka(v.Get("total_amount")); err != nil || amt < 1000 || amt > 50_000_000 {
		writeJSON(w, map[string]string{"status": "FAILED", "failedreason": "Invalid amount"})
		return
	}
	tran := v.Get("tran_id")
	key := s.next("SK")
	s.txns[tran] = &Txn{TranID: tran, SessionKey: key, Amount: v.Get("total_amount"), Status: "UNATTEMPTED",
		SuccessURL: v.Get("success_url"), FailURL: v.Get("fail_url"), CancelURL: v.Get("cancel_url"),
		IPNURL: v.Get("ipn_url"), Values: v}
	writeJSON(w, map[string]string{"status": "SUCCESS", "sessionkey": key,
		"GatewayPageURL": s.URL + "/pay?session=" + key})
}

func (s *Server) element(t *Txn) map[string]string {
	amt, _ := paygate.ParseTaka(t.Amount)
	risk, title := "0", "Safe"
	if t.Risky {
		risk, title = "1", "Risky"
	}
	return map[string]string{"status": t.Status, "tran_id": t.TranID, "val_id": t.ValID, "amount": t.Amount,
		"store_amount": paygate.Taka(amt - amt*25/1000), "currency": "BDT", "bank_tran_id": t.BankTranID,
		"card_type": t.CardType, "tran_date": "2026-12-23 10:00:00", "value_a": t.Values.Get("value_a"),
		"risk_level": risk, "risk_title": title, "APIConnect": "DONE"}
}

func (s *Server) validate(w http.ResponseWriter, v url.Values) {
	for _, t := range s.txns {
		if t.ValID != "" && t.ValID == v.Get("val_id") {
			e := s.element(t)
			if e["status"] == "VALID" {
				// A second validation of the same val_id says VALIDATED.
				t.Status = "VALIDATED"
			}
			writeJSON(w, e)
			return
		}
	}
	writeJSON(w, map[string]string{"status": "INVALID_TRANSACTION"})
}

func (s *Server) query(w http.ResponseWriter, v url.Values) {
	t := s.txns[v.Get("tran_id")]
	switch {
	case t == nil:
		// As the sandbox answers: one flat object.
		writeJSON(w, map[string]any{"APIConnect": "DONE", "status": "NO_TRANSACTION_FOUND", "tran_id": v.Get("tran_id"),
			"val_id": "", "bank_tran_id": "", "currency": "BDT", "risk_level": "0", "risk_title": "Safe"})
		return
	case t.Status == "UNATTEMPTED":
		// An open session: the sandbox says FAILED, with no bank_tran_id.
		writeJSON(w, map[string]any{"APIConnect": "DONE", "status": "FAILED", "tran_id": t.TranID, "val_id": "",
			"amount": t.Amount, "store_amount": "0.00", "currency": "BDT", "bank_tran_id": nil, "card_type": nil,
			"risk_level": "0", "risk_title": "Safe", "gw_version": 4})
		return
	}
	writeJSON(w, map[string]any{"APIConnect": "DONE", "no_of_trans_found": 1, "element": []any{s.element(t)}})
}

func (s *Server) refund(w http.ResponseWriter, v url.Values) {
	if id := v.Get("refund_trans_id"); id == "" || len(id) > 30 {
		writeJSON(w, map[string]string{"APIConnect": "INVALID_REQUEST", "status": "failed", "errorReason": "refund_trans_id is required"})
		return
	}
	for _, t := range s.txns {
		if t.BankTranID != "" && t.BankTranID == v.Get("bank_tran_id") {
			rf := Refund{RefID: s.next("RF"), TransID: v.Get("refund_trans_id"), Amount: v.Get("refund_amount"), Status: "processing"}
			t.Refunds = append(t.Refunds, rf)
			writeJSON(w, map[string]string{"APIConnect": "DONE", "bank_tran_id": t.BankTranID, "trans_id": t.TranID,
				"refund_ref_id": rf.RefID, "status": "success"})
			return
		}
	}
	writeJSON(w, map[string]string{"APIConnect": "DONE", "status": "failed", "errorReason": "Invalid bank_tran_id"})
}

func (s *Server) refundQuery(w http.ResponseWriter, v url.Values) {
	for _, t := range s.txns {
		for i, rf := range t.Refunds {
			if rf.RefID == v.Get("refund_ref_id") {
				if rf.Status == "processing" {
					t.Refunds[i].Status = "refunded"
				}
				writeJSON(w, map[string]string{"APIConnect": "DONE", "refund_ref_id": rf.RefID, "status": t.Refunds[i].Status})
				return
			}
		}
	}
	writeJSON(w, map[string]string{"APIConnect": "DONE", "status": "cancelled", "errorReason": "not found"})
}

// Callback is what SSLCommerz delivers after the payer acts: the browser's
// POST to the return URL, and the same form posted to the IPN URL.
type Callback struct {
	ReturnURL string
	Form      url.Values
}

func (s *Server) finish(tranID, status, cardType string) (Callback, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.txns[tranID]
	if t == nil {
		return Callback{}, fmt.Errorf("sslcommerztest: no checkout %q", tranID)
	}
	t.Status, t.CardType = status, cardType
	f := url.Values{"tran_id": {tranID}, "status": {status}, "value_a": {t.Values.Get("value_a")}}
	ret := t.FailURL
	switch status {
	case "VALID":
		t.ValID, t.BankTranID = s.next("VAL"), s.next("BTX")
		f.Set("val_id", t.ValID)
		f.Set("amount", t.Amount)
		f.Set("bank_tran_id", t.BankTranID)
		f.Set("card_type", cardType)
		ret = t.SuccessURL
	case "FAILED":
		// A declined attempt carries the bank's bank_tran_id (the docs'
		// FAILED sample); an open session does not.
		t.BankTranID = s.next("BTX")
		f.Set("bank_tran_id", t.BankTranID)
	case "CANCELLED":
		ret = t.CancelURL
	}
	return Callback{ReturnURL: ret, Form: f}, nil
}

// Pay plays a payer who paid by cardType (e.g. "BKASH-BKash", "VISA-Dutch Bangla").
func (s *Server) Pay(tranID, cardType string) (Callback, error) {
	return s.finish(tranID, "VALID", cardType)
}

// Fail plays a payment the bank declined.
func (s *Server) Fail(tranID string) (Callback, error) { return s.finish(tranID, "FAILED", "") }

// Cancel plays a payer who backed out.
func (s *Server) Cancel(tranID string) (Callback, error) { return s.finish(tranID, "CANCELLED", "") }

// Pending plays a bank that has not answered yet.
func (s *Server) Pending(tranID string) error { _, err := s.finish(tranID, "PENDING", ""); return err }

// SetAmount changes what the gateway will say was paid: a tampered or
// mismatched payment, for testing that the application refuses it.
func (s *Server) SetAmount(tranID, taka string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.txns[tranID]; t != nil {
		t.Amount = taka
	}
}

// SetRisky makes the gateway report the checkout with risk_level 1.
func (s *Server) SetRisky(tranID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.txns[tranID]; t != nil {
		t.Risky = true
	}
}

// Txn returns a copy of a checkout, or nil.
func (s *Server) Txn(tranID string) *Txn {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.txns[tranID]
	if t == nil {
		return nil
	}
	c := *t
	return &c
}

// SendIPN posts the callback's form to the checkout's IPN URL, as
// SSLCommerz does, and returns the HTTP status.
func (s *Server) SendIPN(ctx context.Context, tranID string, cb Callback) (int, error) {
	t := s.Txn(tranID)
	if t == nil || t.IPNURL == "" {
		return 0, fmt.Errorf("sslcommerztest: no IPN URL for %q", tranID)
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, t.IPNURL, strings.NewReader(cb.Form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	c := &http.Client{Timeout: 10 * time.Second}
	resp, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
