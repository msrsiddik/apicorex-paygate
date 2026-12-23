package paygate_test

import (
	"context"
	"errors"
	"log"
	"net/http"

	"github.com/msrsiddik/apicorex-paygate"
	"github.com/msrsiddik/apicorex-paygate/bkash"
	"github.com/msrsiddik/apicorex-paygate/nagad"
	"github.com/msrsiddik/apicorex-paygate/sslcommerz"
)

// Intent is the application's own record of a payment.
type Intent struct {
	TranID, Gateway, GatewayRef string
	Amount                      int64 // poisha
	Paid                        bool
}

// Store is wherever the application keeps intents.
type Store interface {
	Create(ctx context.Context, in Intent) error
	ByTranID(ctx context.Context, tranID string) (Intent, error)
	ByGatewayRef(ctx context.Context, gateway, ref string) (Intent, error)
	// Settle marks the intent paid and grants what it buys, in one
	// transaction, once: a second call for a paid intent does nothing.
	Settle(ctx context.Context, tranID string, r paygate.Result) error
}

// One Provider per gateway account. A platform that also lets its
// customers collect into their own accounts builds one per customer
// account, from that customer's stored credentials.
func providers() map[string]paygate.Provider {
	ssl, err := sslcommerz.New(sslcommerz.Config{StoreID: "store", StorePassword: "secret", Sandbox: true})
	if err != nil {
		log.Fatal(err)
	}
	bk, err := bkash.New(bkash.Config{AppKey: "key", AppSecret: "secret", Username: "user", Password: "pass", Sandbox: true})
	if err != nil {
		log.Fatal(err)
	}
	ng, err := nagad.New(nagad.Config{MerchantID: "123456789012345", MerchantPrivateKey: "…", NagadPublicKey: "…", Sandbox: true})
	if err != nil {
		log.Fatal(err)
	}
	return map[string]paygate.Provider{ssl.Name(): ssl, bk.Name(): bk, ng.Name(): ng}
}

// checkout starts a payment for an amount the application computed.
func checkout(ctx context.Context, db Store, p paygate.Provider, amount int64) (string, error) {
	tran := paygate.NewTranID("EK")
	st, err := p.Start(ctx, paygate.Checkout{TranID: tran, Amount: amount, Currency: "BDT",
		Description: "Pro, 1 month", ReturnURL: "https://example.com/pay/return/" + p.Name(),
		NotifyURL: "https://example.com/pay/notify/" + p.Name()})
	if err != nil {
		return "", err
	}
	if err := db.Create(ctx, Intent{TranID: tran, Gateway: p.Name(), GatewayRef: st.GatewayRef, Amount: amount}); err != nil {
		return "", err
	}
	return st.RedirectURL, nil
}

// returned handles the payer's return (and SSLCommerz's IPN): it finds the
// intent, asks the gateway, checks, settles.
func returned(db Store, p paygate.Provider) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		cb := paygate.CallbackValues(r)
		ref := p.CallbackRef(cb)
		var in Intent
		var err error
		if ref.TranID != "" {
			in, err = db.ByTranID(ctx, ref.TranID)
		} else {
			in, err = db.ByGatewayRef(ctx, p.Name(), ref.GatewayRef)
		}
		if err != nil || in.Gateway != p.Name() {
			http.Error(w, "unknown payment", http.StatusNotFound)
			return
		}
		ref.TranID, ref.GatewayRef = in.TranID, in.GatewayRef
		res, err := p.Verify(ctx, ref, cb)
		if err != nil {
			http.Error(w, "try again shortly", http.StatusBadGateway)
			return
		}
		switch err := res.Check(in.TranID, in.Amount); {
		case err == nil:
			if err := db.Settle(ctx, in.TranID, res); err != nil {
				http.Error(w, "try again shortly", http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte("paid"))
		case errors.Is(err, paygate.ErrMismatch):
			log.Printf("payment %s: %v", in.TranID, err) // an incident, not a payment
			http.Error(w, "payment does not match", http.StatusConflict)
		default:
			_, _ = w.Write([]byte(string(res.Status)))
		}
	}
}

func Example() {
	var db Store // the application's
	ps := providers()
	http.HandleFunc("POST /pay/{gateway}", func(w http.ResponseWriter, r *http.Request) {
		p, ok := ps[r.PathValue("gateway")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		to, err := checkout(r.Context(), db, p, 50000) // 500 taka
		if err != nil {
			http.Error(w, "gateway unavailable", http.StatusBadGateway)
			return
		}
		http.Redirect(w, r, to, http.StatusSeeOther)
	})
	for name, p := range ps {
		http.Handle("/pay/return/"+name, returned(db, p))
		http.Handle("/pay/notify/"+name, returned(db, p))
	}
}
