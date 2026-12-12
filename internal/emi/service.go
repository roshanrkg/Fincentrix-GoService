package emi

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"fincentrix-ledger/internal/events"
	"fincentrix-ledger/internal/finance"
	"fincentrix-ledger/internal/ledger"

	"github.com/shopspring/decimal"
)

var (
	ErrScheduleNotFound    = errors.New("emi schedule not found for this loan application")
	ErrNoPendingEMI        = errors.New("no pending or overdue EMI found for this loan")
	ErrEMIAlreadyPaid      = errors.New("requested EMI installment is already paid")
	ErrIdempotencyConflict = errors.New("idempotency key was already used with a different request payload")
	ErrMissingIdempotency  = errors.New("Idempotency-Key header is required")
)

type DisburseRequest struct {
	ApplicationID  uint64 `json:"application_id"`
	ApplicationRef string `json:"application_ref"`
	UserID         uint64 `json:"user_id"`
	Principal      string `json:"principal"`       // e.g. "500000.00"
	AnnualRatePct  string `json:"annual_rate_pct"` // e.g. "10.49"
	TenureMonths   int    `json:"tenure_months"`
	DisbursalDate  string `json:"disbursal_date"` // YYYY-MM-DD or RFC3339 (defaults to today)
}

type DisburseResponse struct {
	AlreadyInitialized bool            `json:"already_initialized"`
	ApplicationID      uint64          `json:"application_id"`
	ApplicationRef     string          `json:"application_ref"`
	TransactionRef     string          `json:"transaction_ref,omitempty"`
	MonthlyEMI         string          `json:"monthly_emi"`
	TotalInterest      string          `json:"total_interest"`
	TotalPayable       string          `json:"total_payable"`
	TenureMonths       int             `json:"tenure_months"`
	Schedule           *ScheduleResult `json:"schedule"`
}

type InstallmentRecord struct {
	ID                 uint64     `json:"id"`
	InstallmentNo      int        `json:"installment_no"`
	DueDate            string     `json:"due_date"`
	OpeningBalance     string     `json:"opening_balance"`
	EMIAmount          string     `json:"emi_amount"`
	PrincipalComponent string     `json:"principal_component"`
	InterestComponent  string     `json:"interest_component"`
	LateFee            string     `json:"late_fee"`
	TotalDue           string     `json:"total_due"`
	ClosingBalance     string     `json:"closing_balance"`
	Status             string     `json:"status"`
	PaidAt             *time.Time `json:"paid_at,omitempty"`
	LedgerTxnID        *uint64    `json:"ledger_txn_id,omitempty"`
}

type ScheduleSummary struct {
	ApplicationID         uint64             `json:"application_id"`
	ApplicationRef        string             `json:"application_ref"`
	UserID                uint64             `json:"user_id"`
	TotalInstallments     int                `json:"total_installments"`
	PaidInstallments      int                `json:"paid_installments"`
	RemainingInstallments int                `json:"remaining_installments"`
	OverdueInstallments   int                `json:"overdue_installments"`
	TotalPrincipal        string             `json:"total_principal"`
	PaidPrincipal         string             `json:"paid_principal"`
	OutstandingPrincipal  string             `json:"outstanding_principal"`
	TotalInterestPaid     string             `json:"total_interest_paid"`
	IsClosed              bool               `json:"is_closed"`
	NextDueEMI            *InstallmentRecord `json:"next_due_emi"`
}

type ScheduleResult struct {
	Summary      ScheduleSummary     `json:"summary"`
	Installments []InstallmentRecord `json:"installments"`
}

type PayEMIRequest struct {
	ApplicationID  uint64
	UserID         uint64
	InstallmentNo  int    // Optional: 0 means next unpaid installment
	PaymentMethod  string // UPI, NETBANKING, AUTO_DEBIT
	IdempotencyKey string
}

type PayEMIResponse struct {
	IdempotentReplay     bool   `json:"idempotent_replay"`
	TransactionRef       string `json:"transaction_ref"`
	ApplicationID        uint64 `json:"application_id"`
	ApplicationRef       string `json:"application_ref"`
	InstallmentNo        int    `json:"installment_no"`
	DueDate              string `json:"due_date"`
	PaidAt               string `json:"paid_at"`
	PaymentMethod        string `json:"payment_method"`
	EMIAmount            string `json:"emi_amount"`
	PrincipalPaid        string `json:"principal_paid"`
	InterestPaid         string `json:"interest_paid"`
	LateFeePaid          string `json:"late_fee_paid"`
	TotalPaid            string `json:"total_paid"`
	OutstandingPrincipal string `json:"outstanding_principal"`
	RemainingEMIs        int    `json:"remaining_emis"`
	LoanClosed           bool   `json:"loan_closed"`
}

type Service struct {
	db          *sql.DB
	ledgerSvc   *ledger.Service
	publisher   *events.Publisher
	lateFeeFlat decimal.Decimal
}

func NewService(db *sql.DB, ledgerSvc *ledger.Service, publisher *events.Publisher, lateFeeFlat decimal.Decimal) *Service {
	return &Service{
		db:          db,
		ledgerSvc:   ledgerSvc,
		publisher:   publisher,
		lateFeeFlat: lateFeeFlat,
	}
}

// DisburseLoan idempotently generates the amortization schedule and posts the disbursal double-entry journal.
func (s *Service) DisburseLoan(ctx context.Context, req DisburseRequest) (*DisburseResponse, error) {
	if req.ApplicationID == 0 || req.UserID == 0 {
		return nil, errors.New("application_id and user_id are required")
	}
	if req.ApplicationRef == "" {
		req.ApplicationRef = fmt.Sprintf("APP-%d", req.ApplicationID)
	}

	principal, err := decimal.NewFromString(req.Principal)
	if err != nil {
		return nil, fmt.Errorf("invalid principal %q: %w", req.Principal, err)
	}
	annualRate, err := decimal.NewFromString(req.AnnualRatePct)
	if err != nil {
		return nil, fmt.Errorf("invalid annual_rate_pct %q: %w", req.AnnualRatePct, err)
	}

	disbursalDate := parseDateOrNow(req.DisbursalDate)

	// Check if already initialized (idempotent)
	existing, err := s.GetSchedule(ctx, req.ApplicationID)
	if err == nil && existing != nil && existing.Summary.TotalInstallments > 0 {
		var monthlyEMI string
		if len(existing.Installments) > 0 {
			monthlyEMI = existing.Installments[0].EMIAmount
		}
		return &DisburseResponse{
			AlreadyInitialized: true,
			ApplicationID:      req.ApplicationID,
			ApplicationRef:     existing.Summary.ApplicationRef,
			MonthlyEMI:         monthlyEMI,
			TenureMonths:       existing.Summary.TotalInstallments,
			Schedule:           existing,
		}, nil
	}

	plan, err := finance.GenerateSchedule(principal, annualRate, req.TenureMonths, disbursalDate)
	if err != nil {
		return nil, err
	}

	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, fmt.Errorf("begin tx failed: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Re-check inside tx to prevent concurrent double initialization
	var existingCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM emi_schedules WHERE application_id = ? FOR UPDATE`, req.ApplicationID).Scan(&existingCount); err != nil {
		return nil, err
	}
	if existingCount > 0 {
		_ = tx.Rollback()
		sched, _ := s.GetSchedule(ctx, req.ApplicationID)
		return &DisburseResponse{
			AlreadyInitialized: true,
			ApplicationID:      req.ApplicationID,
			ApplicationRef:     req.ApplicationRef,
			TenureMonths:       existingCount,
			Schedule:           sched,
		}, nil
	}

	// 1. Ensure per-loan receivable account
	if _, err := s.ledgerSvc.EnsureLoanReceivableAccountTx(ctx, tx, req.ApplicationID, req.UserID, req.ApplicationRef); err != nil {
		return nil, err
	}

	// 2. Post balanced disbursal double-entry journal:
	//    DEBIT  LOAN_PRINCIPAL_RECEIVABLE:<appID>  (Asset increases — borrower owes us principal)
	//    CREDIT PLATFORM_CASH                      (Asset decreases — cash disbursed to borrower)
	postedTxn, err := s.ledgerSvc.PostTransactionTx(ctx, tx, ledger.PostTransactionInput{
		TransactionType: ledger.TxnDisbursal,
		ApplicationID:   req.ApplicationID,
		UserID:          req.UserID,
		IdempotencyKey:  fmt.Sprintf("disburse:%d", req.ApplicationID),
		Description:     fmt.Sprintf("Loan disbursal for %s (%d months @ %s%% p.a.)", req.ApplicationRef, req.TenureMonths, annualRate.StringFixed(2)),
		Entries: []ledger.EntryInput{
			{
				AccountCode: ledger.LoanReceivableAccountCode(req.ApplicationID),
				EntryType:   ledger.EntryDebit,
				Amount:      principal.Round(2),
			},
			{
				AccountCode: ledger.AccountPlatformCash,
				EntryType:   ledger.EntryCredit,
				Amount:      principal.Round(2),
			},
		},
	})
	if err != nil {
		return nil, err
	}

	// 3. Insert all amortization schedule installments
	insertStmt, err := tx.PrepareContext(ctx, `
		INSERT INTO emi_schedules
		(application_id, application_ref, user_id, installment_no, due_date,
		 opening_balance, emi_amount, principal_component, interest_component,
		 late_fee, closing_balance, status)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, '0.00', ?, 'PENDING')
	`)
	if err != nil {
		return nil, fmt.Errorf("prepare emi insert failed: %w", err)
	}
	defer insertStmt.Close()

	for _, inst := range plan.Installments {
		_, err := insertStmt.ExecContext(
			ctx,
			req.ApplicationID,
			req.ApplicationRef,
			req.UserID,
			inst.InstallmentNo,
			inst.DueDate.Format("2006-01-02"),
			inst.OpeningBalance.StringFixed(2),
			inst.EMIAmount.StringFixed(2),
			inst.PrincipalComponent.StringFixed(2),
			inst.InterestComponent.StringFixed(2),
			inst.ClosingBalance.StringFixed(2),
		)
		if err != nil {
			return nil, fmt.Errorf("insert installment %d failed: %w", inst.InstallmentNo, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit disbursal tx failed: %w", err)
	}

	// 4. Emit loan.disbursed event to Redis Streams
	s.publisher.Publish(ctx, events.EventLoanDisbursed, map[string]any{
		"application_id":  req.ApplicationID,
		"application_ref": req.ApplicationRef,
		"user_id":         req.UserID,
		"transaction_ref": postedTxn.TransactionRef,
		"principal":       principal.StringFixed(2),
		"annual_rate_pct": annualRate.StringFixed(2),
		"tenure_months":   req.TenureMonths,
		"monthly_emi":     plan.MonthlyEMI.StringFixed(2),
		"total_interest":  plan.TotalInterest.StringFixed(2),
		"total_payable":   plan.TotalPayable.StringFixed(2),
		"first_due_date":  plan.Installments[0].DueDate.Format("2006-01-02"),
	})

	sched, err := s.GetSchedule(ctx, req.ApplicationID)
	if err != nil {
		return nil, err
	}

	return &DisburseResponse{
		AlreadyInitialized: false,
		ApplicationID:      req.ApplicationID,
		ApplicationRef:     req.ApplicationRef,
		TransactionRef:     postedTxn.TransactionRef,
		MonthlyEMI:         plan.MonthlyEMI.StringFixed(2),
		TotalInterest:      plan.TotalInterest.StringFixed(2),
		TotalPayable:       plan.TotalPayable.StringFixed(2),
		TenureMonths:       req.TenureMonths,
		Schedule:           sched,
	}, nil
}

// GetSchedule returns the complete amortization schedule and real-time repayment summary for a loan.
func (s *Service) GetSchedule(ctx context.Context, applicationID uint64) (*ScheduleResult, error) {
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT id, application_ref, user_id, installment_no, due_date,
		        opening_balance, emi_amount, principal_component, interest_component,
		        late_fee, closing_balance, status, paid_at, ledger_txn_id
		 FROM emi_schedules
		 WHERE application_id = ?
		 ORDER BY installment_no ASC`,
		applicationID,
	)
	if err != nil {
		return nil, fmt.Errorf("query emi_schedules failed: %w", err)
	}
	defer rows.Close()

	installments := make([]InstallmentRecord, 0)
	var appRef string
	var userID uint64

	totalPrincipal := decimal.Zero
	paidPrincipal := decimal.Zero
	totalInterestPaid := decimal.Zero
	paidCount := 0
	overdueCount := 0
	var nextDue *InstallmentRecord

	for rows.Next() {
		var rec InstallmentRecord
		var dueDate time.Time
		var paidAt sql.NullTime
		var txnID sql.NullInt64

		if err := rows.Scan(
			&rec.ID, &appRef, &userID, &rec.InstallmentNo, &dueDate,
			&rec.OpeningBalance, &rec.EMIAmount, &rec.PrincipalComponent, &rec.InterestComponent,
			&rec.LateFee, &rec.ClosingBalance, &rec.Status, &paidAt, &txnID,
		); err != nil {
			return nil, err
		}

		rec.DueDate = dueDate.Format("2006-01-02")
		if paidAt.Valid {
			t := paidAt.Time
			rec.PaidAt = &t
		}
		if txnID.Valid {
			u := uint64(txnID.Int64)
			rec.LedgerTxnID = &u
		}

		emiDec, _ := decimal.NewFromString(rec.EMIAmount)
		lateDec, _ := decimal.NewFromString(rec.LateFee)
		prinDec, _ := decimal.NewFromString(rec.PrincipalComponent)
		intDec, _ := decimal.NewFromString(rec.InterestComponent)

		rec.TotalDue = emiDec.Add(lateDec).StringFixed(2)
		totalPrincipal = totalPrincipal.Add(prinDec)

		if rec.Status == "PAID" {
			paidCount++
			paidPrincipal = paidPrincipal.Add(prinDec)
			totalInterestPaid = totalInterestPaid.Add(intDec)
		} else {
			if rec.Status == "OVERDUE" {
				overdueCount++
			}
			if nextDue == nil {
				copyRec := rec
				nextDue = &copyRec
			}
		}

		installments = append(installments, rec)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(installments) == 0 {
		return nil, ErrScheduleNotFound
	}

	remainingCount := len(installments) - paidCount
	outstandingPrincipal := totalPrincipal.Sub(paidPrincipal)
	if outstandingPrincipal.IsNegative() {
		outstandingPrincipal = decimal.Zero
	}

	return &ScheduleResult{
		Summary: ScheduleSummary{
			ApplicationID:         applicationID,
			ApplicationRef:        appRef,
			UserID:                userID,
			TotalInstallments:     len(installments),
			PaidInstallments:      paidCount,
			RemainingInstallments: remainingCount,
			OverdueInstallments:   overdueCount,
			TotalPrincipal:        totalPrincipal.StringFixed(2),
			PaidPrincipal:         paidPrincipal.StringFixed(2),
			OutstandingPrincipal:  outstandingPrincipal.StringFixed(2),
			TotalInterestPaid:     totalInterestPaid.StringFixed(2),
			IsClosed:              remainingCount == 0,
			NextDueEMI:            nextDue,
		},
		Installments: installments,
	}, nil
}

// PayEMI processes a single EMI payment with strict idempotency, row-level locking, and balanced double-entry accounting.
func (s *Service) PayEMI(ctx context.Context, req PayEMIRequest) (*PayEMIResponse, error) {
	if req.IdempotencyKey == "" {
		return nil, ErrMissingIdempotency
	}
	if req.PaymentMethod == "" {
		req.PaymentMethod = "UPI"
	}

	reqHash := computeRequestHash(fmt.Sprintf("pay-emi:%d:%d:%s", req.ApplicationID, req.InstallmentNo, req.PaymentMethod))
	endpoint := fmt.Sprintf("POST /internal/loans/%d/pay-emi", req.ApplicationID)

	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, fmt.Errorf("begin tx failed: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// 1. Check idempotency key inside the transaction
	var storedHash, storedBody string
	var storedStatus int
	err = tx.QueryRowContext(
		ctx,
		`SELECT request_hash, status_code, response_body FROM idempotency_keys WHERE idempotency_key = ? FOR UPDATE`,
		req.IdempotencyKey,
	).Scan(&storedHash, &storedStatus, &storedBody)

	if err == nil {
		if storedHash != reqHash {
			return nil, ErrIdempotencyConflict
		}
		var cached PayEMIResponse
		if unmarshalErr := json.Unmarshal([]byte(storedBody), &cached); unmarshalErr != nil {
			return nil, fmt.Errorf("corrupt cached idempotency response: %w", unmarshalErr)
		}
		cached.IdempotentReplay = true
		return &cached, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("check idempotency key failed: %w", err)
	}

	// 2. Lock the target EMI installment row (FOR UPDATE)
	var emiID, userID uint64
	var appRef, status string
	var installmentNo int
	var dueDate time.Time
	var emiAmtStr, prinStr, intStr, lateFeeStr string

	var row *sql.Row
	if req.InstallmentNo > 0 {
		row = tx.QueryRowContext(
			ctx,
			`SELECT id, application_ref, user_id, installment_no, due_date,
			        emi_amount, principal_component, interest_component, late_fee, status
			 FROM emi_schedules
			 WHERE application_id = ? AND installment_no = ?
			 FOR UPDATE`,
			req.ApplicationID, req.InstallmentNo,
		)
	} else {
		row = tx.QueryRowContext(
			ctx,
			`SELECT id, application_ref, user_id, installment_no, due_date,
			        emi_amount, principal_component, interest_component, late_fee, status
			 FROM emi_schedules
			 WHERE application_id = ? AND status IN ('PENDING', 'OVERDUE')
			 ORDER BY installment_no ASC
			 LIMIT 1
			 FOR UPDATE`,
			req.ApplicationID,
		)
	}

	if err := row.Scan(
		&emiID, &appRef, &userID, &installmentNo, &dueDate,
		&emiAmtStr, &prinStr, &intStr, &lateFeeStr, &status,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNoPendingEMI
		}
		return nil, fmt.Errorf("lock emi row failed: %w", err)
	}

	if status == "PAID" {
		return nil, ErrEMIAlreadyPaid
	}

	emiAmt := decimal.RequireFromString(emiAmtStr).Round(2)
	prinAmt := decimal.RequireFromString(prinStr).Round(2)
	intAmt := decimal.RequireFromString(intStr).Round(2)
	lateFeeAmt := decimal.RequireFromString(lateFeeStr).Round(2)
	totalPaid := emiAmt.Add(lateFeeAmt).Round(2)

	// 3. Build balanced double-entry journal:
	//    DEBIT  PLATFORM_CASH                       = totalPaid
	//    CREDIT LOAN_PRINCIPAL_RECEIVABLE:<appID>   = prinAmt
	//    CREDIT INTEREST_INCOME                     = intAmt (if > 0)
	//    CREDIT LATE_FEE_INCOME                     = lateFeeAmt (if > 0)
	entries := []ledger.EntryInput{
		{
			AccountCode: ledger.AccountPlatformCash,
			EntryType:   ledger.EntryDebit,
			Amount:      totalPaid,
		},
		{
			AccountCode: ledger.LoanReceivableAccountCode(req.ApplicationID),
			EntryType:   ledger.EntryCredit,
			Amount:      prinAmt,
		},
	}
	if intAmt.IsPositive() {
		entries = append(entries, ledger.EntryInput{
			AccountCode: ledger.AccountInterestIncome,
			EntryType:   ledger.EntryCredit,
			Amount:      intAmt,
		})
	}
	if lateFeeAmt.IsPositive() {
		entries = append(entries, ledger.EntryInput{
			AccountCode: ledger.AccountLateFeeIncome,
			EntryType:   ledger.EntryCredit,
			Amount:      lateFeeAmt,
		})
	}

	postedTxn, err := s.ledgerSvc.PostTransactionTx(ctx, tx, ledger.PostTransactionInput{
		TransactionType: ledger.TxnEMIPayment,
		ApplicationID:   req.ApplicationID,
		UserID:          userID,
		IdempotencyKey:  req.IdempotencyKey,
		PaymentMethod:   req.PaymentMethod,
		Description:     fmt.Sprintf("EMI #%d repayment for %s via %s", installmentNo, appRef, req.PaymentMethod),
		Entries:         entries,
	})
	if err != nil {
		return nil, err
	}

	// 4. Mark installment PAID
	paidAt := time.Now()
	_, err = tx.ExecContext(
		ctx,
		`UPDATE emi_schedules
		 SET status = 'PAID', paid_at = ?, ledger_txn_id = ?
		 WHERE id = ?`,
		paidAt, postedTxn.ID, emiID,
	)
	if err != nil {
		return nil, fmt.Errorf("update emi status failed: %w", err)
	}

	// 5. Compute updated remaining EMIs & outstanding principal inside tx
	var remainingEMIs int
	var outstandingStr string
	if err := tx.QueryRowContext(
		ctx,
		`SELECT COUNT(*), COALESCE(SUM(principal_component), 0.00)
		 FROM emi_schedules
		 WHERE application_id = ? AND status != 'PAID'`,
		req.ApplicationID,
	).Scan(&remainingEMIs, &outstandingStr); err != nil {
		return nil, fmt.Errorf("query remaining balance failed: %w", err)
	}

	outstandingDec := decimal.RequireFromString(outstandingStr).Round(2)
	loanClosed := remainingEMIs == 0

	resp := &PayEMIResponse{
		IdempotentReplay:     false,
		TransactionRef:       postedTxn.TransactionRef,
		ApplicationID:        req.ApplicationID,
		ApplicationRef:       appRef,
		InstallmentNo:        installmentNo,
		DueDate:              dueDate.Format("2006-01-02"),
		PaidAt:               paidAt.UTC().Format(time.RFC3339),
		PaymentMethod:        req.PaymentMethod,
		EMIAmount:            emiAmt.StringFixed(2),
		PrincipalPaid:        prinAmt.StringFixed(2),
		InterestPaid:         intAmt.StringFixed(2),
		LateFeePaid:          lateFeeAmt.StringFixed(2),
		TotalPaid:            totalPaid.StringFixed(2),
		OutstandingPrincipal: outstandingDec.StringFixed(2),
		RemainingEMIs:        remainingEMIs,
		LoanClosed:           loanClosed,
	}

	// 6. Persist idempotency record atomically in the same transaction
	respBytes, err := json.Marshal(resp)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO idempotency_keys (idempotency_key, endpoint, request_hash, status_code, response_body)
		 VALUES (?, ?, ?, 200, ?)`,
		req.IdempotencyKey, endpoint, reqHash, string(respBytes),
	); err != nil {
		return nil, fmt.Errorf("store idempotency record failed: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit pay-emi tx failed: %w", err)
	}

	// 7. Publish domain events to Redis Streams
	s.publisher.Publish(ctx, events.EventEMIPaid, map[string]any{
		"application_id":        req.ApplicationID,
		"application_ref":       appRef,
		"user_id":               userID,
		"transaction_ref":       postedTxn.TransactionRef,
		"installment_no":        installmentNo,
		"principal_paid":        resp.PrincipalPaid,
		"interest_paid":         resp.InterestPaid,
		"late_fee_paid":         resp.LateFeePaid,
		"total_paid":            resp.TotalPaid,
		"payment_method":        req.PaymentMethod,
		"outstanding_principal": resp.OutstandingPrincipal,
		"remaining_emis":        remainingEMIs,
		"loan_closed":           loanClosed,
	})

	if loanClosed {
		s.publisher.Publish(ctx, events.EventLoanClosed, map[string]any{
			"application_id":  req.ApplicationID,
			"application_ref": appRef,
			"user_id":         userID,
			"closed_at":       paidAt.UTC().Format(time.RFC3339),
		})
	}

	return resp, nil
}

// SweepOverdueEMIs transitions past-due PENDING installments to OVERDUE, applies late fee, and emits emi.overdue events.
func (s *Service) SweepOverdueEMIs(ctx context.Context) (int, error) {
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT id, application_id, application_ref, user_id, installment_no, due_date, emi_amount
		 FROM emi_schedules
		 WHERE status = 'PENDING' AND due_date < CURDATE()`,
	)
	if err != nil {
		return 0, fmt.Errorf("query overdue candidates failed: %w", err)
	}
	defer rows.Close()

	type candidate struct {
		ID             uint64
		ApplicationID  uint64
		ApplicationRef string
		UserID         uint64
		InstallmentNo  int
		DueDate        time.Time
		EMIAmount      string
	}
	var list []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.ID, &c.ApplicationID, &c.ApplicationRef, &c.UserID, &c.InstallmentNo, &c.DueDate, &c.EMIAmount); err != nil {
			return 0, err
		}
		list = append(list, c)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	updated := 0
	for _, c := range list {
		res, err := s.db.ExecContext(
			ctx,
			`UPDATE emi_schedules
			 SET status = 'OVERDUE', late_fee = CASE WHEN late_fee = 0 THEN ? ELSE late_fee END
			 WHERE id = ? AND status = 'PENDING'`,
			s.lateFeeFlat.StringFixed(2), c.ID,
		)
		if err != nil {
			log.Printf("[sweeper] failed to mark EMI id=%d overdue: %v", c.ID, err)
			continue
		}
		if aff, _ := res.RowsAffected(); aff > 0 {
			updated++
			s.publisher.Publish(ctx, events.EventEMIOverdue, map[string]any{
				"application_id":  c.ApplicationID,
				"application_ref": c.ApplicationRef,
				"user_id":         c.UserID,
				"installment_no":  c.InstallmentNo,
				"due_date":        c.DueDate.Format("2006-01-02"),
				"emi_amount":      c.EMIAmount,
				"late_fee":        s.lateFeeFlat.StringFixed(2),
			})
		}
	}

	return updated, nil
}

func computeRequestHash(input string) string {
	sum := sha256.Sum256([]byte(input))
	return hex.EncodeToString(sum[:])
}

func parseDateOrNow(raw string) time.Time {
	if raw == "" {
		return time.Now()
	}
	layouts := []string{"2006-01-02", time.RFC3339, "2006-01-02 15:04:05"}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t
		}
	}
	return time.Now()
}
