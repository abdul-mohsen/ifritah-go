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

## Backend PR order

The credit-source endpoint branch (#108) is stacked on the atomic-sale branch (#105). Integrate #105 before #108 so the stacked branch keeps the intended base.