package sslcommerz_test

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/msrsiddik/apicorex-paygate"
	"github.com/msrsiddik/apicorex-paygate/sslcommerz"
	"github.com/msrsiddik/apicorex-paygate/sslcommerz/sslcommerztest"
)

func newPair(t *testing.T) (*sslcommerz.Client, *sslcommerztest.Server) {
	t.Helper()
	gw := sslcommerztest.New(t, "store1", "pass1")
	c, err := sslcommerz.New(sslcommerz.Config{StoreID: "store1", StorePassword: "pass1", BaseURL: gw.URL})
	if err != nil {
		t.Fatal(err)
	}
	return c, gw
}

func checkout(tran string, amount int64) paygate.Checkout {
	return paygate.Checkout{TranID: tran, Amount: amount, Description: "Pro, 1 month", PayerPhone: "01812345678",
		ReturnURL: "https://shop.test/pay/return?x=1", NotifyURL: "https://shop.test/pay/ipn",
		Metadata: map[string]string{"value_a": "tenant-green", "ignored": "x"}}
}

func TestNewNeedsCredentials(t *testing.T) {
	if _, err := sslcommerz.New(sslcommerz.Config{StoreID: "x"}); !errors.Is(err, paygate.ErrInvalid) {
		t.Fatalf("err %v", err)
	}
}

func TestPaidThroughCallbackAndIPN(t *testing.T) {
	c, gw := newPair(t)
	ctx := context.Background()
	tran := paygate.NewTranID("")
	st, err := c.Start(ctx, checkout(tran, 125050))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(st.RedirectURL, gw.URL+"/pay?session=") || st.GatewayRef == "" {
		t.Fatalf("started %+v", st)
	}
	sent := gw.Txn(tran).Values
	if sent.Get("total_amount") != "1250.50" || sent.Get("value_a") != "tenant-green" || sent.Get("ignored") != "" ||
		sent.Get("ipn_url") != "https://shop.test/pay/ipn" || !strings.Contains(sent.Get("success_url"), "status=success") ||
		!strings.Contains(sent.Get("success_url"), "x=1") || sent.Get("product_name") != "Pro, 1 month" {
		t.Fatalf("session request %v", sent)
	}

	cb, err := gw.Pay(tran, "BKASH-BKash")
	if err != nil {
		t.Fatal(err)
	}
	if ref := c.CallbackRef(cb.Form); ref.TranID != tran {
		t.Fatalf("ref %+v", ref)
	}
	r, err := c.Verify(ctx, c.CallbackRef(cb.Form), cb.Form)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Check(tran, 125050); err != nil {
		t.Fatalf("check %v (%+v)", err, r)
	}
	if r.Method != "bkash" || r.GatewayTxn == "" || r.Fee != 3126 || r.PaidAt.IsZero() || len(r.Raw) == 0 {
		t.Fatalf("result %+v", r)
	}
	// A retried IPN validates again: VALIDATED is paid too.
	r2, err := c.Verify(ctx, paygate.Ref{TranID: tran}, cb.Form)
	if err != nil || r2.Status != paygate.StatusPaid {
		t.Fatalf("revalidate %+v %v", r2, err)
	}
	// Without a val_id, Verify asks by tran_id.
	r3, err := c.Verify(ctx, paygate.Ref{TranID: tran}, url.Values{"tran_id": {tran}, "status": {"VALID"}})
	if err != nil || r3.Check(tran, 125050) != nil {
		t.Fatalf("by tran_id %+v %v", r3, err)
	}
}

func TestForgedCallbackIsNotTrusted(t *testing.T) {
	c, gw := newPair(t)
	ctx := context.Background()
	tran := paygate.NewTranID("")
	if _, err := c.Start(ctx, checkout(tran, 5000)); err != nil {
		t.Fatal(err)
	}
	// The payer never paid; a forged success callback with a made-up val_id.
	forged := url.Values{"tran_id": {tran}, "status": {"VALID"}, "val_id": {"FAKE"}, "amount": {"50.00"}}
	r, err := c.Verify(ctx, c.CallbackRef(forged), forged)
	if err != nil {
		t.Fatal(err)
	}
	if r.Status == paygate.StatusPaid || r.Check(tran, 5000) == nil {
		t.Fatalf("forged callback paid: %+v", r)
	}
	// Another payment's genuine val_id, replayed against this one.
	other := paygate.NewTranID("")
	c.Start(ctx, checkout(other, 1000)) //nolint:errcheck
	cb, _ := gw.Pay(other, "VISA")
	r, _ = c.Verify(ctx, paygate.Ref{TranID: tran}, cb.Form)
	if err := r.Check(tran, 5000); !errors.Is(err, paygate.ErrMismatch) {
		t.Fatalf("replayed val_id: %v (%+v)", err, r)
	}
}

func TestAmountMismatch(t *testing.T) {
	c, gw := newPair(t)
	ctx := context.Background()
	tran := paygate.NewTranID("")
	c.Start(ctx, checkout(tran, 5000)) //nolint:errcheck
	cb, _ := gw.Pay(tran, "VISA-Brac bank")
	gw.SetAmount(tran, "49.99")
	r, err := c.Verify(ctx, paygate.Ref{TranID: tran}, cb.Form)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Check(tran, 5000); !errors.Is(err, paygate.ErrMismatch) {
		t.Fatalf("mismatch: %v", err)
	}
	if r.Method != "card" {
		t.Fatalf("method %q", r.Method)
	}
}

func TestStatuses(t *testing.T) {
	c, gw := newPair(t)
	ctx := context.Background()
	start := func() string {
		tran := paygate.NewTranID("")
		if _, err := c.Start(ctx, checkout(tran, 1000)); err != nil {
			t.Fatal(err)
		}
		return tran
	}
	// An open session nobody paid on: SSLCommerz says FAILED with no
	// bank_tran_id. Pending, not failed: the payer may still be paying.
	tran := start()
	if r, err := c.Query(ctx, paygate.Ref{TranID: tran}); err != nil || r.Status != paygate.StatusPending {
		t.Fatalf("unattempted %+v %v", r, err)
	}
	// A tran_id SSLCommerz never saw: unknown.
	if r, err := c.Query(ctx, paygate.Ref{TranID: "NEVERSTARTED1"}); err != nil || r.Status != paygate.StatusUnknown {
		t.Fatalf("never started %+v %v", r, err)
	}
	tran = start()
	cb, _ := gw.Cancel(tran)
	if r, _ := c.Verify(ctx, c.CallbackRef(cb.Form), cb.Form); r.Status != paygate.StatusCanceled {
		t.Fatalf("cancel %+v", r)
	}
	tran = start()
	cb, _ = gw.Fail(tran)
	if r, _ := c.Verify(ctx, c.CallbackRef(cb.Form), cb.Form); r.Status != paygate.StatusFailed {
		t.Fatalf("fail %+v", r)
	}
	tran = start()
	gw.Pending(tran) //nolint:errcheck
	if r, _ := c.Query(ctx, paygate.Ref{TranID: tran}); r.Status != paygate.StatusPending || r.Status.Final() {
		t.Fatalf("pending %+v", r)
	}
	if _, err := c.Query(ctx, paygate.Ref{}); !errors.Is(err, paygate.ErrInvalid) {
		t.Fatalf("no tran id: %v", err)
	}
}

func TestStartRefusals(t *testing.T) {
	c, gw := newPair(t)
	ctx := context.Background()
	if _, err := c.Start(ctx, paygate.Checkout{TranID: "T", Amount: 0, ReturnURL: "https://x"}); !errors.Is(err, paygate.ErrInvalid) {
		t.Fatalf("zero amount: %v", err)
	}
	bad, _ := sslcommerz.New(sslcommerz.Config{StoreID: "store1", StorePassword: "wrong", BaseURL: gw.URL})
	_, err := bad.Start(ctx, checkout(paygate.NewTranID(""), 1000))
	var ge *paygate.GatewayError
	if !errors.As(err, &ge) || !strings.Contains(ge.Message, "Credential") {
		t.Fatalf("bad credentials: %v", err)
	}
	// SSLCommerz takes 10.00 to 500000.00 BDT and a tran_id of 30 at most.
	for _, co := range []paygate.Checkout{checkout(paygate.NewTranID(""), 999), checkout(paygate.NewTranID(""), 50_000_001),
		checkout(strings.Repeat("A", 31), 1000)} {
		if _, err := c.Start(ctx, co); !errors.Is(err, paygate.ErrInvalid) {
			t.Fatalf("%d %q: %v", co.Amount, co.TranID, err)
		}
	}
	if _, err := c.Start(ctx, checkout(paygate.NewTranID(""), 50_000_000)); err != nil {
		t.Fatalf("500000.00: %v", err)
	}
}

func TestBadCredentialsAreAnErrorNotAStatus(t *testing.T) {
	c, gw := newPair(t)
	ctx := context.Background()
	tran := paygate.NewTranID("")
	c.Start(ctx, checkout(tran, 5000)) //nolint:errcheck
	cb, _ := gw.Pay(tran, "VISA")
	bad, _ := sslcommerz.New(sslcommerz.Config{StoreID: "store1", StorePassword: "wrong", BaseURL: gw.URL})
	var ge *paygate.GatewayError
	if _, err := bad.Verify(ctx, paygate.Ref{TranID: tran}, cb.Form); !errors.As(err, &ge) || ge.Code != "INVALID_REQUEST" {
		t.Fatalf("verify with a wrong password: %v", err)
	}
	if _, err := bad.Query(ctx, paygate.Ref{TranID: tran}); !errors.As(err, &ge) {
		t.Fatalf("query with a wrong password: %v", err)
	}
}

func TestRiskyPaymentIsPaidButFlagged(t *testing.T) {
	c, gw := newPair(t)
	ctx := context.Background()
	tran := paygate.NewTranID("")
	c.Start(ctx, checkout(tran, 5000)) //nolint:errcheck
	cb, _ := gw.Pay(tran, "VISA")
	r, err := c.Verify(ctx, paygate.Ref{TranID: tran}, cb.Form)
	if err != nil || r.Status != paygate.StatusPaid || r.Review != "" {
		t.Fatalf("safe payment: %+v %v", r, err)
	}
	tran = paygate.NewTranID("")
	c.Start(ctx, checkout(tran, 5000)) //nolint:errcheck
	cb, _ = gw.Pay(tran, "VISA")
	gw.SetRisky(tran)
	r, err = c.Verify(ctx, paygate.Ref{TranID: tran}, cb.Form)
	if err != nil || r.Status != paygate.StatusPaid || r.Review != "Risky" {
		t.Fatalf("risky payment: %+v %v", r, err)
	}
}

func TestRefund(t *testing.T) {
	c, gw := newPair(t)
	ctx := context.Background()
	tran := paygate.NewTranID("")
	c.Start(ctx, checkout(tran, 5000)) //nolint:errcheck
	cb, _ := gw.Pay(tran, "VISA")
	r, _ := c.Verify(ctx, paygate.Ref{TranID: tran}, cb.Form)
	if _, err := c.Refund(ctx, paygate.RefundRequest{Ref: paygate.Ref{TranID: tran}, Amount: 5000}); !errors.Is(err, paygate.ErrInvalid) {
		t.Fatalf("refund without bank_tran_id: %v", err)
	}
	rf, err := c.Refund(ctx, paygate.RefundRequest{Ref: paygate.Ref{TranID: tran, GatewayTxn: r.GatewayTxn}, Amount: 2000,
		RefundID: "RF-1", Reason: "duplicate"})
	if err != nil || rf.Status != paygate.StatusPending || rf.GatewayRefundID == "" {
		t.Fatalf("refund %+v %v", rf, err)
	}
	if got := gw.Txn(tran).Refunds; len(got) != 1 || got[0].Amount != "20.00" {
		t.Fatalf("gateway refunds %+v", got)
	}
	done, err := c.RefundStatus(ctx, rf.GatewayRefundID)
	if err != nil || done.Status != paygate.StatusPaid {
		t.Fatalf("refund status %+v %v", done, err)
	}
	if got := gw.Txn(tran).Refunds; got[0].TransID != "RF-1" {
		t.Fatalf("refund_trans_id = %q", got[0].TransID)
	}
	if bad, _ := c.Refund(ctx, paygate.RefundRequest{Ref: paygate.Ref{GatewayTxn: "nope"}, Amount: 1, RefundID: "RF-2"}); bad.Status != paygate.StatusFailed {
		t.Fatalf("unknown bank_tran_id %+v", bad)
	}
	// refund_trans_id is mandatory (SSLCommerz, since 24 Feb 2025), string(30).
	for _, id := range []string{"", strings.Repeat("R", 31)} {
		if _, err := c.Refund(ctx, paygate.RefundRequest{Ref: paygate.Ref{GatewayTxn: r.GatewayTxn}, Amount: 1000, RefundID: id}); !errors.Is(err, paygate.ErrInvalid) {
			t.Fatalf("RefundID %q: %v", id, err)
		}
	}
}

func TestMethodOf(t *testing.T) {
	for in, want := range map[string]string{"": "", "BKASH-BKash": "bkash", "NAGAD-Nagad": "nagad", "DBBLMOBILEB-Dbbl Mobile Banking": "rocket",
		"VISA-Dutch Bangla": "card", "MASTER-City Bank": "card", "CITYBANKIB-Internet Bank": "bank", "UPAY-Upay": "upay"} {
		if got := sslcommerz.MethodOf(in); got != want {
			t.Errorf("MethodOf(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTranDateZone(t *testing.T) {
	gw := sslcommerztest.New(t, "store1", "pass1")
	ctx := context.Background()
	for _, tc := range []struct {
		zone *time.Location
		want time.Time
	}{{nil, time.Date(2026, 12, 23, 4, 0, 0, 0, time.UTC)}, {time.UTC, time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)}} {
		c, _ := sslcommerz.New(sslcommerz.Config{StoreID: "store1", StorePassword: "pass1", BaseURL: gw.URL, TimeZone: tc.zone})
		tran := paygate.NewTranID("")
		c.Start(ctx, checkout(tran, 5000)) //nolint:errcheck
		cb, _ := gw.Pay(tran, "VISA")
		r, err := c.Verify(ctx, paygate.Ref{TranID: tran}, cb.Form)
		if err != nil || !r.PaidAt.Equal(tc.want) {
			t.Fatalf("zone %v: paid at %v (%v), want %v", tc.zone, r.PaidAt, err, tc.want)
		}
	}
}

func TestFailedAttemptHasNoFee(t *testing.T) {
	c, gw := newPair(t)
	ctx := context.Background()
	tran := paygate.NewTranID("")
	c.Start(ctx, checkout(tran, 5000)) //nolint:errcheck
	cb, _ := gw.Fail(tran)
	r, err := c.Verify(ctx, c.CallbackRef(cb.Form), cb.Form)
	if err != nil || r.Status != paygate.StatusFailed || r.Fee != 0 {
		t.Fatalf("failed attempt: %+v %v", r, err)
	}
}
