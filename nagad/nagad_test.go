package nagad_test

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/msrsiddik/apicorex-paygate"
	"github.com/msrsiddik/apicorex-paygate/nagad"
	"github.com/msrsiddik/apicorex-paygate/nagad/nagadtest"
)

func setup(t *testing.T) (*nagad.Client, *nagadtest.Server) {
	t.Helper()
	fake := nagadtest.New(t, "123456789012345")
	c, err := nagad.New(nagad.Config{MerchantID: fake.MerchantID, MerchantPrivateKey: fake.MerchantPrivateKey,
		NagadPublicKey: fake.NagadPublicKey, BaseURL: fake.URL + "/"})
	if err != nil {
		t.Fatal(err)
	}
	return c, fake
}

func checkout(tran string, amount int64) paygate.Checkout {
	return paygate.Checkout{TranID: tran, Amount: amount, Currency: "BDT", Description: "Pro, 1 month",
		ReturnURL: "https://pay.example.com/return/nagad?x=1", Metadata: map[string]string{"plan": "pro-1m"}}
}

func callback(t *testing.T, cb nagadtest.Callback) url.Values {
	t.Helper()
	u, err := url.Parse(cb.URL)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query()
}

func TestNewChecksKeys(t *testing.T) {
	fake := nagadtest.New(t, "m")
	if _, err := nagad.New(nagad.Config{MerchantID: "m"}); !errors.Is(err, paygate.ErrInvalid) {
		t.Fatalf("missing: %v", err)
	}
	if _, err := nagad.New(nagad.Config{MerchantID: "m", MerchantPrivateKey: "not a key", NagadPublicKey: fake.NagadPublicKey}); !errors.Is(err, paygate.ErrInvalid) {
		t.Fatalf("bad private key: %v", err)
	}
	// Swapped: a public key where the private one goes.
	if _, err := nagad.New(nagad.Config{MerchantID: "m", MerchantPrivateKey: fake.NagadPublicKey, NagadPublicKey: fake.NagadPublicKey}); !errors.Is(err, paygate.ErrInvalid) {
		t.Fatalf("swapped keys: %v", err)
	}
}

// Nagad hands keys out as bare base64, without PEM armour.
func TestBareBase64Keys(t *testing.T) {
	fake := nagadtest.New(t, "m")
	bare := func(p string) string {
		b, _ := pem.Decode([]byte(p))
		return base64.StdEncoding.EncodeToString(b.Bytes)
	}
	priv, err := nagad.ParsePrivateKey(bare(fake.MerchantPrivateKey))
	if err != nil {
		t.Fatal(err)
	}
	// PKCS#1 too.
	pkcs1 := base64.StdEncoding.EncodeToString(x509.MarshalPKCS1PrivateKey(priv))
	if _, err := nagad.ParsePrivateKey(pkcs1); err != nil {
		t.Fatal(err)
	}
	if _, err := nagad.ParsePublicKey(bare(fake.NagadPublicKey)); err != nil {
		t.Fatal(err)
	}
}

func TestPaidThroughCallback(t *testing.T) {
	ctx := context.Background()
	c, fake := setup(t)
	tran := paygate.NewTranID("EK")
	st, err := c.Start(ctx, checkout(tran, 125050))
	if err != nil {
		t.Fatal(err)
	}
	if st.GatewayRef == "" || !strings.HasPrefix(st.RedirectURL, fake.URL+"/pay?ref=") {
		t.Fatalf("started = %+v", st)
	}
	p := fake.Payment(t, st.GatewayRef)
	if p.Amount != "1250.50" || p.OrderID != tran || p.Currency != nagad.CurrencyBDT || p.Info["plan"] != "pro-1m" {
		t.Fatalf("complete sent %+v", p)
	}

	q := callback(t, fake.Pay(t, st.GatewayRef))
	if q.Get("x") != "1" {
		t.Fatalf("callback lost the return URL's query: %v", q)
	}
	ref := c.CallbackRef(q)
	if ref.TranID != tran || ref.GatewayRef != st.GatewayRef {
		t.Fatalf("ref = %+v", ref)
	}
	r, err := c.Verify(ctx, ref, q)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Check(tran, 125050); err != nil {
		t.Fatalf("check: %v (%+v)", err, r)
	}
	if r.GatewayTxn == "" || r.Method != "nagad" || r.PaidAt.IsZero() {
		t.Fatalf("result = %+v", r)
	}
}

func TestForgedCallbackIsNotTrusted(t *testing.T) {
	ctx := context.Background()
	c, _ := setup(t)
	tran := paygate.NewTranID("EK")
	st, err := c.Start(ctx, checkout(tran, 50000))
	if err != nil {
		t.Fatal(err)
	}
	q := url.Values{"order_id": {tran}, "payment_ref_id": {st.GatewayRef}, "status": {"Success"}, "status_code": {"00_0000_000"}}
	r, err := c.Verify(ctx, c.CallbackRef(q), q)
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != paygate.StatusPending {
		t.Fatalf("forged success = %s", r.Status)
	}
}

func TestStatuses(t *testing.T) {
	ctx := context.Background()
	c, fake := setup(t)
	for _, tc := range []struct {
		play func(testing.TB, string) nagadtest.Callback
		want paygate.Status
	}{{fake.Cancel, paygate.StatusCanceled}, {fake.Fail, paygate.StatusFailed}} {
		st, err := c.Start(ctx, checkout(paygate.NewTranID("EK"), 1000))
		if err != nil {
			t.Fatal(err)
		}
		q := callback(t, tc.play(t, st.GatewayRef))
		if r, err := c.Verify(ctx, c.CallbackRef(q), q); err != nil || r.Status != tc.want {
			t.Fatalf("status = %s, %v; want %s", r.Status, err, tc.want)
		}
	}
	// The integration guide's status words (v3.3, 5.2.7).
	st, err := c.Start(ctx, checkout(paygate.NewTranID("EK"), 1000))
	if err != nil {
		t.Fatal(err)
	}
	for word, want := range map[string]paygate.Status{"OrderInitiated": paygate.StatusPending, "Ready": paygate.StatusPending,
		"InProgress": paygate.StatusPending, "OtpSent": paygate.StatusPending, "OtpVerified": paygate.StatusPending,
		"PinGiven": paygate.StatusPending, "Cancelled": paygate.StatusCanceled, "PartialCancelled": paygate.StatusCanceled,
		"Aborted": paygate.StatusCanceled, "InvalidRequest": paygate.StatusFailed, "Fraud": paygate.StatusFailed,
		"UnKnownFailed": paygate.StatusFailed, "Failed": paygate.StatusFailed} {
		fake.SetStatus(t, st.GatewayRef, word)
		if r, err := c.Query(ctx, paygate.Ref{GatewayRef: st.GatewayRef}); err != nil || r.Status != want {
			t.Errorf("%s = %s, %v; want %s", word, r.Status, err, want)
		}
	}
	if r, err := c.Query(ctx, paygate.Ref{GatewayRef: "nope"}); err != nil || r.Status != paygate.StatusUnknown {
		t.Fatalf("unknown = %+v, %v", r, err)
	}
	if _, err := c.Query(ctx, paygate.Ref{TranID: "x"}); !errors.Is(err, paygate.ErrInvalid) {
		t.Fatalf("no ref: %v", err)
	}
}

func TestAmountMismatch(t *testing.T) {
	ctx := context.Background()
	c, fake := setup(t)
	tran := paygate.NewTranID("EK")
	st, _ := c.Start(ctx, checkout(tran, 100000))
	q := callback(t, fake.Pay(t, st.GatewayRef))
	fake.SetAmount(t, st.GatewayRef, "1.00")
	r, err := c.Verify(ctx, c.CallbackRef(q), q)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Check(tran, 100000); !errors.Is(err, paygate.ErrMismatch) {
		t.Fatalf("check = %v", err)
	}
}

func TestAnswerNotSignedByNagad(t *testing.T) {
	c, fake := setup(t)
	fake.BadSignature = true
	_, err := c.Start(context.Background(), checkout(paygate.NewTranID("EK"), 1000))
	var ge *paygate.GatewayError
	if !errors.As(err, &ge) || !strings.Contains(ge.Message, "not signed") {
		t.Fatalf("err = %v", err)
	}
	if n := fake.Count("check-out/complete"); n != 0 {
		t.Fatalf("completed %d times after a bad signature", n)
	}
}

// A merchant ID Nagad does not know: the client reports Nagad's refusal.
func TestUnknownMerchantIsRefused(t *testing.T) {
	fake := nagadtest.New(t, "m1")
	other := nagadtest.New(t, "m2")
	c, err := nagad.New(nagad.Config{MerchantID: "m1", MerchantPrivateKey: fake.MerchantPrivateKey,
		NagadPublicKey: other.NagadPublicKey, BaseURL: other.URL})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Start(context.Background(), checkout(paygate.NewTranID("EK"), 1000))
	var ge *paygate.GatewayError
	if !errors.As(err, &ge) || ge.Code != "INVALID_MERCHANT" || ge.HTTPStatus != 422 || !strings.Contains(ge.Message, "RPG") {
		t.Fatalf("err = %v", err)
	}
}

func TestStartRefusals(t *testing.T) {
	ctx := context.Background()
	c, _ := setup(t)
	for _, tran := range []string{"has-dash", strings.Repeat("A", 21), "AB12"} {
		if _, err := c.Start(ctx, checkout(tran, 1000)); !errors.Is(err, paygate.ErrInvalid) {
			t.Fatalf("%q: %v", tran, err)
		}
	}
	tran := paygate.NewTranID("EK")
	if _, err := c.Start(ctx, checkout(tran, 1000)); err != nil {
		t.Fatal(err)
	}
	_, err := c.Start(ctx, checkout(tran, 1000))
	var ge *paygate.GatewayError
	if !errors.As(err, &ge) || ge.Code != "DUPLICATE_ORDER_ID" {
		t.Fatalf("reused order id: %v", err)
	}
}

func TestChallengeNamedRandom(t *testing.T) {
	c, fake := setup(t)
	fake.RandomKey = true
	if _, err := c.Start(context.Background(), checkout(paygate.NewTranID("EK"), 1000)); err != nil {
		t.Fatalf("initialize answer with \"random\": %v", err)
	}
}

func TestRefundNotSupported(t *testing.T) {
	c, _ := setup(t)
	if _, err := c.Refund(context.Background(), paygate.RefundRequest{Amount: 1}); !errors.Is(err, paygate.ErrNotSupported) {
		t.Fatalf("err = %v", err)
	}
}
