# ifritah-go

## Sale-line discounts

Sale requests send each line's discount through `AddProductToBill` to the existing `bill_product.discount` column. The backend remains the source of truth for line and bill totals; do not calculate or persist accounting totals in the frontend.

## ZATCA NATS connection

Local Compose uses its own `nats` service at `nats://nats:4222`. In deployment, set `NATS_URL` to the private NATS listener owned by the ZATCA daemon and set `NATS_USER`/`NATS_PASSWORD` to the same credentials configured on that daemon. The publisher applies credentials separately, so do not embed them in `NATS_URL`. The deployment `config.env` is the source for these Dokku variables.

Client-side NATS reconnect buffering is disabled (`ReconnectBufSize(-1)`) and transient NATS auth errors do not abort reconnection (`IgnoreAuthErrorAbort`): outbox events retry durably from MySQL, and branch onboarding fails fast with HTTP `503` (JSON `detail`) whenever NATS or the ZATCA daemon is unreachable, unauthenticated, or has no responder instead of buffering one-time OTPs or returning HTTP `500`.

### Testing live ZATCA onboarding availability

Run `scripts/test-zatca-onboard-availability.sh` (uses `bash` + stdlib `python3`, side-effect-free by default) to verify that the backend, NATS transport/auth, and `zatca-daemon` onboarding responder (`control.zatca.onboard.<DBNAME>.*`) are actually available end-to-end:

```bash
# On the Dokku deployment host (checks Dokku config, host-gateway, config.env parity,
# backend container /healthz + /version + container->NATS TCP + redacted logs,
# live NATS responder probe, and zatca-daemon /healthz tenant readiness):
./scripts/test-zatca-onboard-availability.sh --tenant <tenant> --config /opt/deployment/config.env

# Direct NATS responder + optional backend HTTP route check:
NATS_URL=nats://127.0.0.1:4222 NATS_USER=zatca_daemon NATS_PASSWORD=... \
  DBNAME=tenant_<tenant> AUTH_TOKEN=<admin-jwt> \
  ./scripts/test-zatca-onboard-availability.sh --backend-url https://<api-host> --branch-id 1
```

By default, the NATS probe sends a non-destructive `branch_id=0` / empty-OTP request to `control.zatca.onboard.<DBNAME>.0` (rejected synchronously by `zatca-daemon` before touching MySQL or Fatoora) and the optional HTTP probe sends a non-6-digit `"probe"` OTP expecting HTTP `400`. Pass `--test-otp <6-digits>` only when you intentionally want to submit a real onboarding request.

## Observability (#135)

- **Structured JSON logging**: `pkg/observability` configures `log/slog` JSON logs to `stdout` (100%, zero dropped logs) with `service`, `tenant_id`, `db_name`, `request_id`, `trace_id`, `span_id`, `user_id`, `user_role`, `branch_id`, `method`, `route`, `status`, `duration_ms`, and `error_code`.
- **OpenTelemetry & SQL telemetry**: Standard `OTEL_*` environment variables configure OTLP HTTP protobuf trace export; when unset, a graceful no-op `TracerProvider` is used while W3C `traceparent`/`tracestate`/`baggage` propagation remains active across HTTP (`otelgin`), MySQL (`otelsql` with SQLCommenter + pool limits `DB_MAX_OPEN_CONNS=25`, `DB_MAX_IDLE_CONNS=10`, `DB_CONN_MAX_LIFETIME=5m`, `DB_CONN_MAX_IDLE_TIME=2m`), transactional `outbox`, and NATS (`NATSHeaderCarrier`, strictly case-preserving lowercase `traceparent`, `tracestate`, `baggage`, `x-request-id`, `x-enduser-id`, `x-tenant-id`).
- **Protected `/metrics`**: `GET /metrics` serves Prometheus runtime, HTTP, MySQL `sql.DBStats`, and outbox metrics behind constant-time `Authorization: Bearer <METRICS_TOKEN>` verification. When `METRICS_TOKEN` is unset, `/metrics` fails closed with HTTP `503`.

## Transactional ERP Audit Trail (#136)

- Goose migration `00014_audit_logs.sql` creates the append-only per-tenant `audit_logs` table.
- Goose migration `00015_erp_actor_audit_columns.sql` adds missing `created_by`, `updated_by`, `created_at`, and `updated_at` actor/timestamp columns across core ERP tables (`bill`, `credit_note`, `purchase_bill`, `cash_voucher`, `product`, `client`, `supplier`, `store`, `branches`, `branch_zatca_config`, `company`, `orders`, `user`). All ERP writes populate `created_by`/`updated_by` from the authenticated JWT actor, and entity detail GET responses expose `created_by`, `updated_by`, `created_by_name`, `updated_by_name`, `created_at`, and `updated_at`.
- `pkg/audit` writes sanitized audit records inside the mutating DB transaction (`*sql.Tx`) across sales bills, purchase bills, cash vouchers, stock adjustments, products, clients, suppliers, branches, stores, company profile, settings, orders, branch ZATCA configuration/onboarding, and user/role changes. Secrets (passwords, OTPs, tokens, private keys, CSID credentials, `Authorization` headers) are recursively stripped before JSON serialization.
- `GET /api/v2/audit-logs` exposes read-only, admin-only history with `entity_type`, `entity_id`, `actor_user_id`, `action`, `branch_id`, `from`, `to`, `trace_id`, `limit` (default 50, max 200), and `before_id` cursor pagination.

## Backend PR order

The credit-source endpoint branch (#108) is stacked on the atomic-sale branch (#105). Integrate #105 before #108 so the stacked branch keeps the intended base.