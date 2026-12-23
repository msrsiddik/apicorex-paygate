# apicorex-paygate

One Go interface over Bangladesh's payment gateways:

| Package      | Gateway                               | Refunds |
|--------------|---------------------------------------|---------|
| `sslcommerz` | SSLCommerz (cards, mobile banking, net banking) | yes |
| `bkash`      | bKash Tokenized Checkout v2           | yes |
| `nagad`      | Nagad online payment (v-0.2.0)        | no (Nagad has no merchant refund API) |

Each gateway package comes with a fake gateway for tests
(`sslcommerztest`, `bkashtest`, `nagadtest`): an `httptest.Server` that
speaks the real wire format, plus controls to play the payer.

```
go get github.com/msrsiddik/apicorex-paygate
```

Standard library only. Go 1.26+.

## Design

- **Stateless.** The library talks to gateways and nothing else. Your
  application keeps its own record of each payment (an *intent*) and settles
  it in its own database transaction. Money confirmed and order marked paid
  happen together, so only the application can own that step.
- **One `Provider` per merchant account.** A platform that collects for
  itself and lets each of its customers collect into their own account just
  builds one provider per account. Two kinds of money never share a merchant.
- **Callbacks are never trusted.** A callback only says *which* payment to
  ask about. `Verify` always asks the gateway (validation API, execute,
  verify/payment) and you check the answer with `Result.Check`.
- **Money is `int64` poisha.** No floats. `Taka` and `ParseTaka` convert
  exactly to and from the gateways' decimal strings.

## Flow

```go
p, _ := bkash.New(bkash.Config{AppKey: …, AppSecret: …, Username: …, Password: …, Sandbox: true})

// 1. Start: your TranID, your amount (never the payer's).
tran := paygate.NewTranID("EK")
st, err := p.Start(ctx, paygate.Checkout{
	TranID: tran, Amount: 50000, Currency: "BDT", Description: "Pro, 1 month",
	ReturnURL: "https://example.com/pay/return/bkash",
	NotifyURL: "https://example.com/pay/notify/bkash", // SSLCommerz IPN only
})
// Save the intent with st.GatewayRef, send the payer to st.RedirectURL.

// 2. The payer comes back (or SSLCommerz posts its IPN).
cb := paygate.CallbackValues(r)
ref := p.CallbackRef(cb)            // find your intent by ref.TranID or ref.GatewayRef
res, err := p.Verify(ctx, ref, cb)  // asks the gateway
if err := res.Check(intent.TranID, intent.Amount); err == nil {
	// settle once, in one transaction
}

// 3. A reconciler asks about intents nobody heard back about.
res, err = p.Query(ctx, paygate.Ref{TranID: …, GatewayRef: …})
```

See `example_test.go` for a full HTTP wiring, and
[docs/verification.md](docs/verification.md) for what each package was
checked against.

### Per gateway

- **SSLCommerz**: `CallbackRef` gives `TranID`. `Verify` validates the
  `val_id`, else queries by `tran_id`. The IPN posts to `NotifyURL`. Fees come
  back in `Result.Fee`. Refunds start pending: follow them with
  `RefundStatus`.
- **bKash**: name the payment by `GatewayRef` (the `paymentId`): the callback
  carries only that. No money moves until *execute*, and a payment takes one
  execute whatever the result. `Verify` asks bKash first and executes on a
  success callback; `Query` executes only a payment bKash reports verified
  (the payer entered the PIN and never came back). Tokens are cached per
  client and refreshed before expiry; bKash allows two token calls an hour,
  so keep one `Client` per merchant for the life of the process. `Refunds`
  lists a payment's refunds.
- **Nagad**: `TranID` must be 5 to 20 letters and digits (`NewTranID`
  fits). Requests are RSA-sealed and signed. Answers must carry Nagad's
  signature. Keys may be PEM or the bare base64 Nagad hands out. `Query`
  needs `GatewayRef`. `Refund` returns `ErrNotSupported`.

## Errors

| Error | Meaning |
|-------|---------|
| `ErrInvalid` | your checkout or config is unusable; fix the call |
| `*GatewayError` | the gateway refused (`Code`, `Message`, `HTTPStatus`) |
| `ErrNotPaid` | `Check` on a result that is not paid |
| `ErrMismatch` | the gateway's answer is about another payment, amount or currency: treat as an incident |
| `ErrNotSupported` | the gateway offers no such call |

`Status` is `paid`, `pending`, `failed`, `canceled` or `unknown`. Only the
first four are final (`Status.Final`). Keep asking about `pending` and
`unknown`.

## Testing with the fakes

```go
fake := bkashtest.New(t, "key", "secret", "user", "pass")
p, _ := bkash.New(bkash.Config{AppKey: "key", AppSecret: "secret",
	Username: "user", Password: "pass", BaseURL: fake.URL})

st, _ := p.Start(ctx, checkout)
cb := fake.Authorize(t, st.GatewayRef) // or Fail, Cancel
// GET cb.URL against your handler, then assert on your intent.
```

- `sslcommerztest`: `Pay`, `Fail`, `Cancel`, `Pending`, `SendIPN`, `SetAmount`.
- `bkashtest`: `Authorize`, `Fail`, `Cancel`, `SetStatus`, `SetAmount`, `ExpireTokens`.
- `nagadtest`: `Pay`, `Fail`, `Cancel`, `SetAmount`, `BadSignature`. It
  makes both key pairs: use `fake.MerchantPrivateKey` and
  `fake.NagadPublicKey`.

The fakes follow the documented APIs. They are not the gateways. Run a
sandbox payment on each gateway before going live.

## Security notes

- Never take the amount from the payer or the callback. Compute it, store
  it with the intent, and `Check` against it.
- Settle idempotently. Callbacks repeat, and the payer's return and the IPN
  race.
- Keep gateway credentials out of logs. `Raw` fields hold gateway answers
  (payer phone numbers, card brands). Store them like any personal data.
- `Metadata` comes back from SSLCommerz unauthenticated. Use it to route,
  never to decide.

## License

MIT
