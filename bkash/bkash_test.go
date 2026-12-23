package bkash_test

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msrsiddik/apicorex-paygate"
	"github.com/msrsiddik/apicorex-paygate/bkash"
	"github.com/msrsiddik/apicorex-paygate/bkash/bkashtest"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func setup(t *testing.T) (*bkash.Client, *bkashtest.Server, *clock) {
	t.Helper()
	fake := bkashtest.New(t, "key", "secret", "user", "pass")
	clk := &clock{t: time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)}
	c, err := bkash.New(bkash.Config{AppKey: "key", AppSecret: "secret", Username: "user", Password: "pass",
		BaseURL: fake.URL + "/", Now: clk.now})
	if err != nil {
		t.Fatal(err)
	}
	return c, fake, clk
}

func checkout(tran string, amount int64) paygate.Checkout {
	return paygate.Checkout{TranID: tran, Amount: amount, Currency: "BDT", Description: "Pro, 1 month",
		PayerPhone: "01712345678", ReturnURL: "https://pay.example.com/return/bkash?x=1"}
}

func callback(t *testing.T, cb bkashtest.Callback) url.Values {
	t.Helper()
	u, err := url.Parse(cb.URL)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query()
}

func TestNewNeedsCredentials(t *testing.T) {
	if _, err := bkash.New(bkash.Config{AppKey: "k"}); !errors.Is(err, paygate.ErrInvalid) {
		t.Fatalf("err = %v", err)
	}
}

func TestPaidThroughCallback(t *testing.T) {
	ctx := context.Background()
	c, fake, _ := setup(t)
	tran := paygate.NewTranID("EK")
	st, err := c.Start(ctx, checkout(tran, 125050))
	if err != nil {
		t.Fatal(err)
	}
	if st.GatewayRef == "" || st.RedirectURL != fake.URL+"/pay?paymentId="+st.GatewayRef {
		t.Fatalf("started = %+v", st)
	}
	p := fake.Payment(t, st.GatewayRef)
	if p.Amount != "1250.50" || p.Invoice != tran || p.Payer != "01712345678" {
		t.Fatalf("create sent %+v", p)
	}

	q := callback(t, fake.Authorize(t, st.GatewayRef))
	if q.Get("x") != "1" {
		t.Fatalf("callback lost the return URL's query: %v", q)
	}
	ref := c.CallbackRef(q)
	if ref.GatewayRef != st.GatewayRef {
		t.Fatalf("ref = %+v", ref)
	}
	r, err := c.Verify(ctx, ref, q)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Check(tran, 125050); err != nil {
		t.Fatalf("check: %v (%+v)", err, r)
	}
	if r.GatewayTxn == "" || r.Method != "bkash" || r.PaidAt.IsZero() || r.Currency != "BDT" {
		t.Fatalf("result = %+v", r)
	}

	// The payer reloads the return page: bKash refuses a second execute, the
	// answer still says paid.
	again, err := c.Verify(ctx, ref, q)
	if err != nil || again.Status != paygate.StatusPaid || again.GatewayTxn != r.GatewayTxn {
		t.Fatalf("second verify = %+v, %v", again, err)
	}
	if n := fake.Count("/auth/grant-token"); n != 1 {
		t.Fatalf("token granted %d times, want 1", n)
	}
	// bKash's samples send the bare id_token.
	if a := fake.LastAuth(); a == "" || strings.HasPrefix(a, "Bearer ") {
		t.Fatalf("Authorization = %q", a)
	}
}

func TestForgedSuccessCallbackIsNotPaid(t *testing.T) {
	ctx := context.Background()
	c, fake, _ := setup(t)
	st, err := c.Start(ctx, checkout(paygate.NewTranID("EK"), 50000))
	if err != nil {
		t.Fatal(err)
	}
	// Nobody authorised it; someone types the success URL.
	q := url.Values{"paymentID": {st.GatewayRef}, "status": {"success"}}
	r, err := c.Verify(ctx, c.CallbackRef(q), q)
	if err != nil {
		t.Fatal(err)
	}
	if r.Status == paygate.StatusPaid || fake.Payment(t, st.GatewayRef).Status != bkashtest.Initiated {
		t.Fatalf("forged callback paid: %+v", r)
	}
	if !errors.Is(r.Check(r.TranID, 50000), paygate.ErrNotPaid) {
		t.Fatal("check passed an unpaid result")
	}
	// The forged URL must not spend the payment's one execute: the real
	// payer still finishes.
	if fake.Payment(t, st.GatewayRef).ExecuteTried {
		t.Fatal("forged callback executed the payment")
	}
	q = callback(t, fake.Authorize(t, st.GatewayRef))
	if r, err := c.Verify(ctx, c.CallbackRef(q), q); err != nil || r.Status != paygate.StatusPaid {
		t.Fatalf("real payer after a forged callback: %+v, %v", r, err)
	}
}

func TestCancelAndFailure(t *testing.T) {
	ctx := context.Background()
	c, fake, _ := setup(t)
	for _, tc := range []struct {
		play func(testing.TB, string) bkashtest.Callback
		want paygate.Status
	}{{fake.Cancel, paygate.StatusCanceled}, {fake.Fail, paygate.StatusFailed}} {
		st, err := c.Start(ctx, checkout(paygate.NewTranID("EK"), 1000))
		if err != nil {
			t.Fatal(err)
		}
		q := callback(t, tc.play(t, st.GatewayRef))
		r, err := c.Verify(ctx, c.CallbackRef(q), q)
		if err != nil || r.Status != tc.want {
			t.Fatalf("status = %s, %v; want %s", r.Status, err, tc.want)
		}
	}
	// A cancel callback for a payment bKash says completed is still paid.
	st, _ := c.Start(ctx, checkout(paygate.NewTranID("EK"), 1000))
	q := callback(t, fake.Authorize(t, st.GatewayRef))
	if _, err := c.Verify(ctx, c.CallbackRef(q), q); err != nil {
		t.Fatal(err)
	}
	q.Set("status", "cancel")
	if r, _ := c.Verify(ctx, c.CallbackRef(q), q); r.Status != paygate.StatusPaid {
		t.Fatalf("cancel after pay = %s", r.Status)
	}
}

func TestQueryExecutesAnAbandonedPayment(t *testing.T) {
	ctx := context.Background()
	c, fake, _ := setup(t)
	st, err := c.Start(ctx, checkout(paygate.NewTranID("EK"), 20000))
	if err != nil {
		t.Fatal(err)
	}
	ref := paygate.Ref{GatewayRef: st.GatewayRef}
	r, err := c.Query(ctx, ref)
	if err != nil || r.Status != paygate.StatusPending {
		t.Fatalf("before the payer: %+v, %v", r, err)
	}
	// The payer is still on bKash's page: the reconciler must not execute,
	// or the payment is dead when they finish.
	if fake.Payment(t, st.GatewayRef).ExecuteTried {
		t.Fatal("query executed an unverified payment")
	}
	fake.Authorize(t, st.GatewayRef) // payer closes the tab after the PIN
	r, err = c.Query(ctx, ref)
	if err != nil || r.Status != paygate.StatusPaid || r.Amount != 20000 {
		t.Fatalf("after: %+v, %v", r, err)
	}

	fake.SetStatus(t, st.GatewayRef, bkashtest.Expired)
	if r, _ := c.Query(ctx, ref); r.Status != paygate.StatusCanceled {
		t.Fatalf("expired = %s", r.Status)
	}
	if r, err := c.Query(ctx, paygate.Ref{GatewayRef: "nope"}); err != nil || r.Status != paygate.StatusUnknown {
		t.Fatalf("unknown = %+v, %v", r, err)
	}
	if _, err := c.Query(ctx, paygate.Ref{TranID: "x"}); !errors.Is(err, paygate.ErrInvalid) {
		t.Fatalf("no paymentID: %v", err)
	}
}

func TestAmountMismatch(t *testing.T) {
	ctx := context.Background()
	c, fake, _ := setup(t)
	tran := paygate.NewTranID("EK")
	st, _ := c.Start(ctx, checkout(tran, 100000))
	q := callback(t, fake.Authorize(t, st.GatewayRef))
	fake.SetAmount(t, st.GatewayRef, "1.00")
	r, err := c.Verify(ctx, c.CallbackRef(q), q)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Check(tran, 100000); !errors.Is(err, paygate.ErrMismatch) {
		t.Fatalf("check = %v", err)
	}
}

func TestTokenRefreshAndRetry(t *testing.T) {
	ctx := context.Background()
	c, fake, clk := setup(t)
	if _, err := c.Start(ctx, checkout(paygate.NewTranID("EK"), 1000)); err != nil {
		t.Fatal(err)
	}
	clk.add(56 * time.Minute) // inside the leeway: renew
	if _, err := c.Start(ctx, checkout(paygate.NewTranID("EK"), 1000)); err != nil {
		t.Fatal(err)
	}
	if g, r := fake.Count("/auth/grant-token"), fake.Count("/auth/refresh-token"); g != 1 || r != 1 {
		t.Fatalf("grant %d refresh %d", g, r)
	}
	// bKash drops the token right after a renewal: the 401 is answered as an
	// error, not with another token call (two an hour, or a one-hour block).
	fake.ExpireTokens()
	_, err := c.Start(ctx, checkout(paygate.NewTranID("EK"), 1000))
	var ge *paygate.GatewayError
	if !errors.As(err, &ge) || ge.HTTPStatus != 401 {
		t.Fatalf("401 inside the cooldown: %v", err)
	}
	if r := fake.Count("/auth/refresh-token"); r != 1 {
		t.Fatalf("refresh %d inside the cooldown", r)
	}
	clk.add(11 * time.Minute) // later: 401, renew, retry once
	if _, err := c.Start(ctx, checkout(paygate.NewTranID("EK"), 1000)); err != nil {
		t.Fatal(err)
	}
	if r := fake.Count("/auth/refresh-token"); r != 2 {
		t.Fatalf("refresh %d", r)
	}

	bad, _ := bkash.New(bkash.Config{AppKey: "key", AppSecret: "wrong", Username: "user", Password: "pass", BaseURL: fake.URL})
	_, err = bad.Start(ctx, checkout(paygate.NewTranID("EK"), 1000))
	if !errors.As(err, &ge) || ge.Gateway != "bkash" || ge.Code != "9999" {
		t.Fatalf("bad credentials: %v", err)
	}
}

func TestStartRefusals(t *testing.T) {
	ctx := context.Background()
	c, _, _ := setup(t)
	co := checkout(paygate.NewTranID("EK"), 1000)
	co.ReturnURL = ""
	if _, err := c.Start(ctx, co); !errors.Is(err, paygate.ErrInvalid) {
		t.Fatalf("no return URL: %v", err)
	}
	co = checkout(paygate.NewTranID("EK"), 1000)
	co.PayerPhone = "a<b"
	if _, err := c.Start(ctx, co); !errors.Is(err, paygate.ErrInvalid) {
		t.Fatalf("payer reference with <: %v", err)
	}
}

func TestRefund(t *testing.T) {
	ctx := context.Background()
	c, fake, _ := setup(t)
	st, _ := c.Start(ctx, checkout(paygate.NewTranID("EK"), 100000))
	q := callback(t, fake.Authorize(t, st.GatewayRef))
	r, err := c.Verify(ctx, c.CallbackRef(q), q)
	if err != nil || r.Status != paygate.StatusPaid {
		t.Fatalf("pay: %+v %v", r, err)
	}
	ref := paygate.Ref{GatewayRef: r.GatewayRef, GatewayTxn: r.GatewayTxn}

	rr, err := c.Refund(ctx, paygate.RefundRequest{Ref: ref, Amount: 40000, RefundID: "RF1", Reason: "asked"})
	if err != nil || rr.Status != paygate.StatusPaid || rr.Amount != 40000 || rr.GatewayRefundID == "" {
		t.Fatalf("refund = %+v, %v", rr, err)
	}
	if got := fake.Payment(t, st.GatewayRef).Refunds; len(got) != 1 || got[0].SKU != "RF1" || got[0].Amount != "400.00" {
		t.Fatalf("fake refunds = %+v", got)
	}
	over, err := c.Refund(ctx, paygate.RefundRequest{Ref: ref, Amount: 60001})
	if err != nil || over.Status != paygate.StatusFailed || !strings.HasPrefix(over.Message, "2072") {
		t.Fatalf("over-refund = %+v, %v", over, err)
	}
	rr2, err := c.Refund(ctx, paygate.RefundRequest{Ref: ref, Amount: 10000, RefundID: "RF2"})
	if err != nil || rr2.Status != paygate.StatusPaid {
		t.Fatalf("second refund = %+v, %v", rr2, err)
	}
	list, err := c.Refunds(ctx, ref)
	if err != nil || len(list) != 2 || list[0].GatewayRefundID != rr.GatewayRefundID ||
		list[1].Amount != 10000 || list[0].Status != paygate.StatusPaid {
		t.Fatalf("refunds = %+v, %v", list, err)
	}
	if _, err := c.Refund(ctx, paygate.RefundRequest{Ref: paygate.Ref{GatewayRef: "x"}, Amount: 1}); !errors.Is(err, paygate.ErrInvalid) {
		t.Fatalf("no trxID: %v", err)
	}
}

func TestParseTimeKeepsMilliseconds(t *testing.T) {
	a, b := bkash.ParseTime("2026-09-20T14:47:02:555 GMT+0600"), bkash.ParseTime("2026-09-20T14:47:02:000")
	if want := time.Date(2026, 9, 20, 8, 47, 2, 555e6, time.UTC); !a.Equal(want) {
		t.Fatalf("a = %v", a)
	}
	if !b.Before(a) || !bkash.ParseTime("junk").IsZero() {
		t.Fatalf("b = %v", b)
	}
}
