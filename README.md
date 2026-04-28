# gateway-service

The public REST API of the Payment Orchestration Gateway. Merchants use it with an API key, admins use it with a login, and the payment page reads its data from it. To run the whole system, start at [payment-platform](https://github.com/shoelfikar/payment-platform).

[openapi.yaml](openapi.yaml) is the contract for the merchant API, the notifications, and the admin API. It lists every field, status, limit, and error code, with descriptions in Indonesian. The tests fail if a route, an error code, or an answer of the code differs from it.

## Create a payment

```bash
curl -i http://127.0.0.1:18080/v1/payments \
	-H "Authorization: Bearer $API_KEY" \
	-H "Idempotency-Key: $(uuidgen)" \
	-d '{"order_reference":"order-1","amount_idr":10000,"method":"qris"}'
```

Send the customer to the `checkout_url` in the answer. Read the latest status with `GET /v1/payments/{id}`.

To give money back, send `POST /v1/payments/{id}/refunds` with its own `Idempotency-Key`:

```bash
curl -i http://127.0.0.1:18080/v1/payments/$PAYMENT_ID/refunds \
	-H "Authorization: Bearer $API_KEY" \
	-H "Idempotency-Key: $(uuidgen)" \
	-d '{"amount_idr":3000}'
```

## Rules for merchants

These rules prevent a lost payment, a second payment, and a second refund.

- **Repeat a request with the same key.** If an answer does not arrive, or if it is 500 or 503, send the same request again with the same `Idempotency-Key`. A new key for the same order gets 409 `order_reference_used`.
- **Do not repeat a refund request after 30 days.** The keys are deleted then. An old payment request is still refused, because one `order_reference` has only one payment. A refund does not have that protection.
- **Deliver an order only when the payment is `paid`.** The return of the customer from a wallet proves nothing.
- **An attempt with the status `unknown` did not fail.** The answer of the provider got lost, and the system searches for the result. Do not create another order for it.
- **A refund with the status `unknown` may have moved the money.** Do not give the money back in another way.
- **Money can arrive late.** An `expired` payment becomes `paid` when the customer still pays it.
- **Check the phone number before you send an OVO payment.** The request goes to that phone at once. Every other attempt is refused until OVO reports a failure or an expiry, for at most 17 minutes.

## Data for the payment page

The payment page of payment-dashboard reads `GET /v1/checkout/{token}`. This endpoint is internal and is not in `openapi.yaml`. It needs no API key, because nobody can guess the token. Do not write the token to a log.

| `state` | Meaning |
|---|---|
| `ready` | The customer can pay with `qr_string`, `virtual_account`, or `redirect_url`, or in the OVO app |
| `preparing` | The code, the number, or the link is not there yet, or a lost one is being replaced. For OVO, the request may already be on the phone |
| `unavailable` | There is nothing that the customer can pay with |
| `expired` | The time is over. Late money can still change the state to `paid` |
| `paid` | The payment is paid |

- `method` is in the answer when the state is `ready` or `preparing`.
- `expires_at` is the end of the code, the number, or the link when the state is `ready`. It can be earlier than the end of the payment. For OVO, it is the end of the request on the phone, also when the state is `preparing`.
- `locked_until` and `server_time` are in the answer while OVO locks the payment. Calculate the remaining time from both, because the clock of the customer can be wrong.
- The answer never contains the name of a provider or an ID.

## API keys and admins

Run these commands in the container of the service. In payment-platform, `make api-key` and `make admin` do it for you.

| Command | What it does |
|---|---|
| `/app api-key create <merchant>` | Creates an API key and shows it once |
| `/app api-key revoke <key ID>` | Makes an API key invalid |
| `/app admin create <email>` | Creates an admin and shows the random password once |
| `/app admin reset-password <email>` | Replaces the password and ends every session of that admin |

The database has only hashes of the keys, the passwords, and the session tokens. A session ends after 12 hours. API keys work only for merchant endpoints, and sessions work only for `/v1/admin`.

The service has no rate limit, also not for logins. Do not open it to the internet without one in front of it.

## Configuration

| Variable | Content |
|---|---|
| `DATABASE_URL` | The address of the database `payment_gateway`, with the user of the same name |
| `TLS_DIR` | The folder with `tls.crt`, `tls.key`, and `ca.crt` for the calls to `payment-service` |
| `CHECKOUT_URL` | The start of the address of the payment page. The service adds the token to it |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | The receiver of the traces, such as `http://jaeger:4317`. If it is empty, no trace is sent |

The service applies new files in `migrations/` when it starts. `make databases` in payment-platform creates the database and the user.

## Develop

Some tests start Postgres in a container. Without Docker, those tests are skipped.

```bash
make test
make lint
make vuln
docker build -t gateway-service .
```
