// Package bkashtest is a fake bKash Tokenized Checkout for tests: token
// grant and refresh, create, execute, payment status and refund, in memory,
// behind an httptest.Server. Point bkash.Config.BaseURL at Server.URL, then
// play the payer with Authorize, Fail or Cancel and follow the returned
// callback as bKash would send the payer back.
//
// Error codes the fake answers with are its own; tests should look at
// statuses, not at codes.
package bkashtest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Payment states as bKash reports them in transactionStatus.
const (
	Initiated = "Initiated"
	Completed = "Completed"
	Cancelled = "Cancelled"
	Failed    = "Failed"
	Expired   = "Expired"
)

// Payment is one payment the fake holds.
type Payment struct {
	PaymentID, Invoice, Payer, CallbackURL string
	Amount                                 string // taka, as sent
	Currency, Intent, Mode                 string
	Status                                 string // transactionStatus
	Authorized                             bool   // the payer entered OTP and PIN
	TrxID                                  string
	Executed                               time.Time
	Refunds                                []Refund
}

// Refund is one refund the fake made.
type Refund struct {
	RefundTrxID, Amount, SKU, Reason string
}

// Callback is where bKash sends the payer back: GET URL.
type Callback struct {
	URL   string
	Query url.Values
}

// Server is the fake.
type Server struct {
	*httptest.Server
	AppKey, AppSecret, Username, Password string

	mu       sync.Mutex
	payments map[string]*Payment // by paymentID
	tokens   map[string]bool     // live id_tokens
	refresh  map[string]bool     // live refresh tokens
	seq      int
	// Calls counts requests by path.
	Calls map[string]int
}

// New starts a fake with the given merchant credentials; closed with the
// test.
func New(t testing.TB, appKey, appSecret, username, password string) *Server {
	s := &Server{AppKey: appKey, AppSecret: appSecret, Username: username, Password: password,
		payments: map[string]*Payment{}, tokens: map[string]bool{}, refresh: map[string]bool{}, Calls: map[string]int{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

func (s *Server) next(prefix string) string {
	s.seq++
	return fmt.Sprintf("%s%08d", prefix, s.seq)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code, msg string) {
	writeJSON(w, http.StatusOK, map[string]string{"statusCode": code, "statusMessage": msg})
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Calls[r.URL.Path]++
	if r.Method == http.MethodGet && r.URL.Path == "/pay" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, "<!doctype html><title>bKash</title><p>fake bKash payment %s</p>", r.URL.Query().Get("paymentID"))
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	var body map[string]string
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		fail(w, "9001", "Invalid request body")
		return
	}
	switch r.URL.Path {
	case "/token/grant", "/token/refresh":
		s.token(w, r, body)
		return
	}
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !s.tokens[tok] || r.Header.Get("X-APP-Key") != s.AppKey {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "Unauthorized"})
		return
	}
	switch r.URL.Path {
	case "/create":
		s.create(w, body)
	case "/execute":
		s.execute(w, body)
	case "/payment/status":
		s.status(w, body)
	case "/payment/refund":
		s.refund(w, body)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) token(w http.ResponseWriter, r *http.Request, body map[string]string) {
	if r.Header.Get("username") != s.Username || r.Header.Get("password") != s.Password ||
		body["app_key"] != s.AppKey || body["app_secret"] != s.AppSecret {
		fail(w, "2001", "Invalid App Key")
		return
	}
	if r.URL.Path == "/token/refresh" {
		if !s.refresh[body["refresh_token"]] {
			fail(w, "2079", "Invalid refresh token")
			return
		}
		delete(s.refresh, body["refresh_token"])
	}
	id, ref := s.next("tok"), s.next("ref")
	s.tokens[id], s.refresh[ref] = true, true
	writeJSON(w, http.StatusOK, map[string]any{"statusCode": "0000", "statusMessage": "Successful",
		"id_token": id, "refresh_token": ref, "expires_in": 3600, "token_type": "Bearer"})
}

func (s *Server) create(w http.ResponseWriter, b map[string]string) {
	amt, err := strconv.ParseFloat(b["amount"], 64)
	switch {
	case b["mode"] != "0011":
		fail(w, "2003", "Invalid mode")
		return
	case err != nil || amt <= 0:
		fail(w, "2007", "Invalid amount")
		return
	case b["callbackURL"] == "" || b["merchantInvoiceNumber"] == "" || b["payerReference"] == "":
		fail(w, "2006", "Missing field")
		return
	case b["currency"] != "BDT" || b["intent"] != "sale":
		fail(w, "2008", "Invalid currency or intent")
		return
	}
	p := &Payment{PaymentID: s.next("TR0011"), Invoice: b["merchantInvoiceNumber"], Payer: b["payerReference"],
		CallbackURL: b["callbackURL"], Amount: b["amount"], Currency: b["currency"], Intent: b["intent"],
		Mode: b["mode"], Status: Initiated}
	s.payments[p.PaymentID] = p
	writeJSON(w, http.StatusOK, map[string]string{"statusCode": "0000", "statusMessage": "Successful",
		"paymentID": p.PaymentID, "bkashURL": s.URL + "/pay?paymentID=" + p.PaymentID,
		"callbackURL": p.CallbackURL, "amount": p.Amount, "currency": p.Currency, "intent": p.Intent,
		"merchantInvoiceNumber": p.Invoice, "transactionStatus": p.Status,
		"paymentCreateTime": time.Now().Format("2006-01-02T15:04:05:000 GMT+0600")})
}

func (s *Server) view(p *Payment) map[string]string {
	v := map[string]string{"statusCode": "0000", "statusMessage": "Successful", "paymentID": p.PaymentID,
		"mode": p.Mode, "payerReference": p.Payer, "amount": p.Amount, "currency": p.Currency,
		"intent": p.Intent, "merchantInvoiceNumber": p.Invoice, "merchantInvoice": p.Invoice,
		"transactionStatus": p.Status}
	if p.Status == Completed {
		v["trxID"] = p.TrxID
		v["customerMsisdn"] = "01770618575"
		v["paymentExecuteTime"] = p.Executed.In(time.FixedZone("BDT", 6*3600)).Format("2006-01-02T15:04:05:000") + " GMT+0600"
	}
	return v
}

func (s *Server) execute(w http.ResponseWriter, b map[string]string) {
	p := s.payments[b["paymentID"]]
	switch {
	case p == nil:
		fail(w, "2117", "Invalid Payment ID")
	case p.Status == Completed:
		fail(w, "2062", "The payment has already been completed")
	case p.Status != Initiated || !p.Authorized:
		fail(w, "2056", "Invalid Payment State")
	default:
		p.Status, p.TrxID, p.Executed = Completed, s.next("BK"), time.Now()
		writeJSON(w, http.StatusOK, s.view(p))
	}
}

func (s *Server) status(w http.ResponseWriter, b map[string]string) {
	p := s.payments[b["paymentID"]]
	if p == nil {
		fail(w, "2117", "Invalid Payment ID")
		return
	}
	writeJSON(w, http.StatusOK, s.view(p))
}

func poisha(taka string) int64 {
	f, err := strconv.ParseFloat(taka, 64)
	if err != nil {
		return -1
	}
	return int64(f*100 + 0.5)
}

func (s *Server) refund(w http.ResponseWriter, b map[string]string) {
	p := s.payments[b["paymentID"]]
	if p == nil || p.Status != Completed || b["trxID"] != p.TrxID {
		fail(w, "2071", "Invalid payment or transaction")
		return
	}
	if b["amount"] == "" { // a status question
		if len(p.Refunds) == 0 {
			fail(w, "2081", "No refund on this transaction")
			return
		}
		last := p.Refunds[len(p.Refunds)-1]
		writeJSON(w, http.StatusOK, map[string]string{"originalTrxID": p.TrxID, "refundTrxID": last.RefundTrxID,
			"transactionStatus": Completed, "amount": last.Amount, "currency": "BDT", "charge": "0.00"})
		return
	}
	left := poisha(p.Amount)
	for _, r := range p.Refunds {
		left -= poisha(r.Amount)
	}
	amt := poisha(b["amount"])
	if amt <= 0 || amt > left {
		fail(w, "2073", "Refund amount exceeds the refundable amount")
		return
	}
	r := Refund{RefundTrxID: s.next("RF"), Amount: b["amount"], SKU: b["sku"], Reason: b["reason"]}
	p.Refunds = append(p.Refunds, r)
	writeJSON(w, http.StatusOK, map[string]string{"originalTrxID": p.TrxID, "refundTrxID": r.RefundTrxID,
		"transactionStatus": Completed, "amount": r.Amount, "currency": "BDT", "charge": "0.00",
		"completedTime": time.Now().Format("2006-01-02T15:04:05:000 GMT+0600")})
}

func (s *Server) back(p *Payment, status string) Callback {
	q := url.Values{"paymentID": {p.PaymentID}, "status": {status}, "signature": {"fake"}}
	u := p.CallbackURL
	if strings.Contains(u, "?") {
		u += "&" + q.Encode()
	} else {
		u += "?" + q.Encode()
	}
	return Callback{URL: u, Query: q}
}

func (s *Server) get(t testing.TB, id string) *Payment {
	t.Helper()
	p := s.payments[id]
	if p == nil {
		t.Fatalf("bkashtest: no payment %q", id)
	}
	return p
}

// Authorize plays a payer who entered their wallet, OTP and PIN; the
// payment waits for the merchant's execute. Returns the success callback.
func (s *Server) Authorize(t testing.TB, paymentID string) Callback {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.get(t, paymentID)
	p.Authorized = true
	return s.back(p, "success")
}

// Fail plays a payer whose payment failed (wrong PIN, low balance).
func (s *Server) Fail(t testing.TB, paymentID string) Callback {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.back(s.get(t, paymentID), "failure")
}

// Cancel plays a payer who pressed cancel.
func (s *Server) Cancel(t testing.TB, paymentID string) Callback {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.back(s.get(t, paymentID), "cancel")
}

// SetStatus forces a payment's transactionStatus (Expired, Failed, …).
func (s *Server) SetStatus(t testing.TB, paymentID, status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.get(t, paymentID).Status = status
}

// SetAmount makes bKash report another amount (a tampered payment).
func (s *Server) SetAmount(t testing.TB, paymentID, taka string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.get(t, paymentID).Amount = taka
}

// ExpireTokens drops every id_token, as bKash does after an hour; refresh
// tokens still work.
func (s *Server) ExpireTokens() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens = map[string]bool{}
}

// Payment returns a copy of a payment.
func (s *Server) Payment(t testing.TB, paymentID string) Payment {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := *s.get(t, paymentID)
	p.Refunds = append([]Refund(nil), p.Refunds...)
	return p
}

// Count returns how often a path was called.
func (s *Server) Count(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Calls[path]
}
