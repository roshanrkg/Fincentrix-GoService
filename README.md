# Fincentrix Ledger & EMI Engine (Go)

Standalone Go microservice responsible for exact decimal EMI amortization schedules, balanced double-entry accounting, idempotent repayment processing, overdue EMI sweeping, and Redis Streams domain event publishing.

## Quick Start

```bash
cd /home/aadija/Downloads/fincentrix-ledger
go test -v ./...
go run ./cmd/server
```

Or run the compiled binary:

```bash
./bin/fincentrix-ledger
```

## Internal API (`http://127.0.0.1:4000`)

All `/internal/*` endpoints require header `X-Internal-Service-Key`.

- `GET /health` — Service, MySQL, and Redis health status.
- `POST /internal/loans/disburse` — Idempotently generates amortization schedule + posts disbursal double-entry journal (`DR LOAN_PRINCIPAL_RECEIVABLE:<id>` / `CR PLATFORM_CASH`) + publishes `loan.disbursed`.
- `GET /internal/loans/{applicationId}/schedule` — Returns repayment summary and full installment schedule.
- `POST /internal/loans/{applicationId}/pay-emi` — Requires `Idempotency-Key` header. Locks target installment (`FOR UPDATE`), posts balanced journal (`DR PLATFORM_CASH` / `CR LOAN_PRINCIPAL_RECEIVABLE:<id>` + `CR INTEREST_INCOME` [+ `CR LATE_FEE_INCOME`]), marks installment `PAID`, and publishes `emi.paid` (and `loan.closed` on final EMI).
- `GET /internal/loans/{applicationId}/ledger` — Returns immutable double-entry ledger history.
- `POST /internal/jobs/sweep-overdue` — Manually triggers the overdue EMI sweeper.

## Redis Stream Events (`fincentrix:ledger:events`)
- `loan.disbursed`
- `emi.paid`
- `emi.overdue`
- `loan.closed`
