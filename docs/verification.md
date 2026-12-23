# Verification against the gateways (2026-12-23)

This file records, gateway by gateway, three things: what was checked
against the official documents, what was run against the gateway's real
sandbox and what came back, and what is still unconfirmed. Each fix
mentioned here has a test in the package, and the package's fake gateway
(`*test`) was changed to answer as the real one did.

Live sandbox runs used only credentials the gateway publishes, or no
credentials at all (probes of error paths). No merchant credentials were
used. Merchant-only flows are marked as still to be run.

---

## SSLCommerz

**Documents:** https://developer.sslcommerz.com/docs (V4 API: initiate
payment, order validation, transaction query by tran_id, refund, refund
query, IPN). Also the official PHP library,
https://github.com/sslcommerz/SSLCommerz-PHP.

### Matched the documents

- Hosts and paths: `gwprocess/v4/api.php`,
  `validator/api/validationserverAPI.php`, and
  `validator/api/merchantTransIDvalidationAPI.php` (used for both queries
  and both refund calls).
- Session request fields, `product_profile`, `shipping_method=NO`, and
  `value_a`..`value_d`.
- Session answer fields: `status`, `failedreason`, `sessionkey`,
  `GatewayPageURL`.
- Validation fields and statuses (VALID / VALIDATED), `store_amount` (the
  fee), `bank_tran_id`, `card_type`, `risk_level`, `risk_title`.
- Refund statuses: initiate answers `success` / `failed` / `processing`;
  refund query answers `refunded` / `processing` / `cancelled`.
- IPN handling: the docs say never trust the IPN on its own and re-validate
  server to server. `Verify` does exactly that.

### Fixed (did not match)

| What | Fix |
|------|-----|
| `refund_trans_id` has been mandatory since 24 Feb 2025, string(30), and was not sent | `Refund` now requires `RefundID` (at most 30 chars) and sends it as `refund_trans_id` |
| `cus_postcode` is mandatory and was not sent | Sent from `Config.Postcode` (default `1000`) |
| `total_amount` must be between 10.00 and 500000.00 BDT; `tran_id` is string(30) | `Start` refuses anything outside these with `ErrInvalid` |
| `INVALID_TRANSACTION` means "invalid val_id", not a declined payment | It now maps to `unknown`, so `Verify` falls back to a query by tran_id |
| `APIConnect` FAILED / INACTIVE / INVALID_REQUEST (bad store credentials) came back as a payment status | `Validate` and `Query` return a `GatewayError` instead |
| `risk_level` 1: the docs say "hold the service and collect customer verification documents" | New `Result.Review` field. The payment is still `paid`, but `Review` is set. `risk_level` is read whether it arrives as a string or a number |

### Run live on the sandbox

These runs used the public demo store `testbox` from the docs' samples, the
docs' test card VISA 4111 1111 1111 1111, and OTP 111111. The sandbox's OTP
page offers three outcomes: Success, Failed, and Success with risk. The
payer was driven with headless Chrome, and the return POST was captured.

| Flow | Result |
|------|--------|
| Open a session (10.50 BDT) | OK. `GatewayPageURL` given |
| Pay: Success | Return POST `status=VALID` with `val_id`. `Verify` gave `paid`, amount 1050, fee 52, method `card`, and `Check` passed. A later query by tran_id also gave `paid` |
| Pay: Failed | Return POST `status=FAILED` with a `bank_tran_id`. `Verify` gave `failed` |
| Pay: Success with risk | Validation answered `risk_level 1` "High risk". `Verify` gave `paid` with `Review="High risk"` |
| Refund 5.00 on a paid payment | Answered `success` with a `refund_ref_id`, which reads as `pending`. Refund query answered `processing`, also `pending` |
| Refund on an unknown bank_tran_id | `failed` "Invalid Request" |
| Validate a made-up val_id | `INVALID_TRANSACTION`, which reads as `unknown` |
| Query a tran_id never sent | `NO_TRANSACTION_FOUND`, a flat object, which reads as `unknown` |
| Validate or query with a wrong password | `APIConnect FAILED`, which returns a `GatewayError` |

The live runs found bugs that the documents alone did not show. All are
fixed:

1. **An open session reads as FAILED.** If a payer has not yet acted, a
   query by tran_id answers `status FAILED` with `bank_tran_id null`. The
   reconciler (Identity runs it 2 min after start) would have closed the
   payment as failed while the payer was still on the page. A real decline
   carries a `bank_tran_id` (seen live, and in the docs' sample). So FAILED
   with no `bank_tran_id` and no `val_id` now reads as `pending` ("no attempt
   yet").
2. **The sandbox writes `tran_date` in UTC**, not Dhaka time. Fix: new
   `Config.TimeZone`. The default is UTC for the sandbox and Asia/Dhaka for
   live (see Unconfirmed).
3. **A failed attempt has `store_amount 0.00`**, which used to come out as a
   fee equal to the whole amount. Fix: `Fee` is set only on paid results.

### Unconfirmed

- **Time zone of live `tran_date`.** The docs give none. Asia/Dhaka is
  assumed; check the first live payment.
- **The risk flag appears only in the validation API.** The query by
  tran_id answered `risk_level 0` for the same risky payment. A payment
  settled by the reconciler (`Query`) instead of the callback (`Verify`)
  carries no `Review`.
- **IPN delivery.** It was not received, because no public host exists yet.
  Its handling is the same validation call that was run live.
- **IPN hash** (`verify_sign` / `verify_key`). It is not checked, because
  every IPN is re-validated server to server, as the docs ask.
- **Refunds need registered IPs.** The live refund API accepts calls only
  from IP addresses registered with SSLCommerz.

---

## bKash

**Documents:** https://developer.bka.sh/docs: Tokenized Checkout v2
(Grant/Refresh Token, Tokenized Without Agreement: Create and Execute
Payment, Query Payment, Refund, Refund Status, error codes). The older
v1.2.0-beta pages (https://developer.bka.sh/v1.2.0-beta/docs/…) were read
for comparison.

### Fixed (did not match)

v0.1.0 was written against v1.2.0-beta (`/tokenized/checkout/create`,
`mode 0011`, and `/payment/refund`). The current documents describe v2, and
even the v1.2.0-beta refund pages point at the v2 refund API. The package
now speaks v2 throughout:

| Call | v2 (now) |
|------|----------|
| Grant / refresh | `/v2/tokenized-checkout/auth/grant-token`, `/auth/refresh-token` (headers `username`, `password`) |
| Create | `/payment/create`: no `mode`; answer `paymentId`, `bkashURL` |
| Execute | `/payment/execute` `{paymentId}`: answer `trxId`, `transactionStatus` |
| Query | `/query/payment` `{paymentId}`: `transactionStatus`, `verificationStatus` |
| Refund | `/refund/payment/transaction` `{paymentId, trxId, refundAmount, sku, reason}`: answer `refundTrxId`, `refundTransactionStatus` |
| Refund status | `/refund/payment/status` `{paymentId, trxId}`: `refundTransactions[]` (new `Refunds` method; `RefundStatus` removed) |
| Errors | `{internalCode, externalCode, errorMessageEn}` on payment calls; `statusCode` / `statusMessage` on token calls |

Other fixes:

- **A paymentId takes one execute, "regardless of the result".** v0.1.0's
  `Query` executed every Initiated payment. A reconciler run while the payer
  was still typing their OTP would have spent the payment's only execute and
  killed it. `Query` now executes only when bKash reports
  `verificationStatus Complete`. `Verify` queries first and does not
  execute a payment reported `Incomplete`, so a forged success URL cannot
  spend the execute either.
- **Token calls are limited to two an hour; a third blocks the app for an
  hour.** A 401 now renews the token only if no token call was made in the
  last 10 minutes. The package doc says to keep one `Client` per merchant.
- **Refunds:** "Any status other than Completed" is a failure, per the
  docs. The SKU and reason are required, at most 255 chars each.
  `payerReference` and the invoice number are at most 255 chars, with no
  `< > &`.
- **Times:** `2026-09-20T14:47:02:555 GMT+0600`. The milliseconds are now
  read, so refunds sort correctly.

### Run live

bKash publishes no public sandbox credentials. The current pages say the
sandbox is "open to everyone", but the credentials come from bKash. So only
credential-free probes were run:

| Probe | Answer |
|-------|--------|
| v2 sandbox grant-token, wrong credentials | 200, `statusCode 9999`, "Invalid or unrecognized access credentials…" |
| v1.2.0-beta sandbox grant, wrong credentials | Same: both versions are up |
| v2 create with a bad token | 401 `{"message":"Unauthorized"}`, which the client handles (renew once, then error) |
| v2 live grant-token (`tokenized.pay.bka.sh`), wrong credentials | 200, `statusCode 9999` "Invalid app key and secret combination": the live v2 path exists |

**Bug found live:** the sandbox's `statusMessage` holds a raw line break
inside the JSON string, which is invalid JSON. That would have lost bKash's
code. Fix: control characters are blanked and the body is read again. The
fake now answers the same way.

### Unconfirmed (needs merchant sandbox credentials from bKash)

- A full create → pay (wallet, OTP, PIN) → execute → query → refund on the
  sandbox. Ask bKash for sandbox credentials.
- **Authorization header.** The pages say "Bearer token", but every sample
  sends the bare `id_token`. The package sends it bare, as the samples do.
- **`verificationStatus` for a payer who finished.** It is documented on
  Query Payment, and its sample shows `Complete` with `Initiated`. Not yet
  seen live.
- What query answers for an Initiated payment more than 24 h old (assumed
  Expired → `canceled`; otherwise the intent expires on our side).
- The HTTP status of v2 error answers. The samples show only bodies; the
  client reads the body whatever the status.

---

## Nagad

**Documents:** Nagad publishes no public API pages. The
"Nagad Online Payment API Integration Guide v3.3 (Oct 2021)", which is
Nagad/Kona's own document but marked NDA, was read from an **unofficial
host**:
https://github.com/codernayeem/payment-sms-courier-api-docs/tree/main/payment-gateways/nagad.
It was cross-checked against an unofficial SDK,
https://github.com/arif98741/nagadApi. Treat everything here as
lower-confidence than the other two gateways.

### Matched the guide

- Headers `X-KM-Api-Version v-0.2.0`, `X-KM-Client-Type PC_WEB`, and
  `X-KM-IP-V4`.
- Initialize (`check-out/initialize/{merchantId}/{orderId}`) with
  `dateTime`, `sensitiveData`, and `signature`. Complete with `currencyCode
  050`, amount to two decimals, the challenge, `merchantCallbackURL`, and
  `additionalMerchantInfo`.
- RSA PKCS#1 v1.5 sealing. Nagad's signature on the initialize answer is
  verified, as the guide requires.
- Callback parameters and `verify/payment/{paymentRefId}` fields.
- No refund API, so `Refund` returns `ErrNotSupported`.

### Fixed

| What | Fix |
|------|-----|
| The guide's statuses OrderInitiated, OtpSent, OtpVerified, PinGiven, PartialCancelled, InvalidRequest, Fraud and UnKnownFailed read as `unknown` | Mapped to pending / canceled / failed |
| orderId is 5 to 20 alphanumerics (was 1 to 20) | `Start` refuses shorter ones |
| The guide's example names the challenge `random` | Read as a fallback when `challenge` is empty |
| The guide documents only `callBackUrl` on complete | A missing `status` is accepted; a status other than Success is still refused |
| **Live:** the sandbox URL `http://sandbox.mynagad.com:10080/…` no longer resolves | `SandboxURL` is now `https://sandbox-ssl.mynagad.com/api/dfs`, which answered |
| **Live:** errors come as HTTP 422 `{reason, message, devMessage}` | `devMessage` is kept in the error message; the fake answers 422 |

### Run live (no credentials)

| Probe | Answer |
|-------|--------|
| Initialize on the sandbox, made-up merchant, really sealed and signed by the client | 422 `16_0006_052` "Invalid Merchant", read as a `GatewayError` |
| Verify an unknown payment reference | `16_0004_999`, which reads as `unknown` |
| Live host `api.mynagad.com` | Up |

### Unconfirmed (needs a Nagad merchant account)

- **Signature algorithm.** The guide says SHA1withRSA; the SDK and this
  package use SHA256withRSA. Confirm with Nagad.
- **`datetime` vs `dateTime`** inside the sealed data. The guide uses both;
  the package uses `datetime`, as the SDK does.
- The live base URL (from the SDK only), and `X-KM-IP-V4` defaulting to
  127.0.0.1.
- A `/` in a payment reference is path-escaped as `%2F`; not tested live.
- Any full payment.

---

## Rocket (Dutch-Bangla Bank mobile banking): no package, by decision

**Research (2026-12-23):** Rocket has **no public merchant API**. There are
no public docs, developer portal or open sandbox.

- DBBL's IPG page
  (https://www.dutchbanglabank.com/electronic-banking/ipg-sevices.html,
  read through the Wayback Machine) is marketing only. It gives phone
  numbers and the 16216 helpline; there is no spec and no onboarding form.
- The direct route is DBBL's e-commerce gateway (formerly Nexus), and Rocket
  is one of its card types. It needs **bank onboarding**: a merchant
  agreement, credentials, and a DBBL-supplied Java client. Its interface is
  known only from merchant code that leaked onto GitHub. It is a SOAP service
  at `ecom.dutchbanglabank.com/ecomws/dbblecomtxn` with `getransid` and
  `getresult`, and a redirect to `ecomm2/ClientHandler`. **It has no refund
  operation.** The hosts resolve but did not answer from here, so they are
  probably IP-restricted.
- Several GitHub "rocket" modules call hosts that do not exist
  (`api.`/`sandbox.dutchbanglabank.com` have no DNS). They are guesses and
  must not be copied.
- Merchants take Rocket through aggregators. **SSLCommerz already offers it**
  on its hosted page ("DBBL Mobile Banking"). The IPN carries
  `card_type: "DBBLMOBILEB-Dbbl Mobile Banking"`, which
  `sslcommerz.MethodOf` reports as `rocket` (tested).

**Decision (owner, 2026-12-23):** no direct Rocket/DBBL gateway. Rocket is
taken only through SSLCommerz's hosted page, and the `DBBLMOBILEB` to
`rocket` mapping in `sslcommerz.MethodOf` stays. There is no `rocket`
package and no Rocket provider or setting. Revisiting this would need DBBL
onboarding first, and then the real spec from DBBL.

**Unconfirmed:** Rocket's wallet number format. It is commonly said to be 12
digits (11 plus a check digit), but no official source confirms this, so
nothing validates it.
