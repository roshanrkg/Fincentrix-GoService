package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

const (
	AccountPlatformCash   = "PLATFORM_CASH"
	AccountInterestIncome = "INTEREST_INCOME"
	AccountLateFeeIncome  = "LATE_FEE_INCOME"

	EntryDebit  = "DEBIT"
	EntryCredit = "CREDIT"

	TxnDisbursal  = "DISBURSAL"
	TxnEMIPayment = "EMI_PAYMENT"
	TxnLateFee    = "LATE_FEE"
)

var (
	ErrUnbalancedJournal = errors.New("double-entry invariant violated: total debits must equal total credits")
	ErrTooFewEntries     = errors.New("a double-entry transaction requires at least 2 entries")
	ErrInvalidEntryAmt   = errors.New("ledger entry amount must be strictly positive")
)

type EntryInput struct {
	AccountCode string
	EntryType   string // DEBIT or CREDIT
	Amount      decimal.Decimal
}

type PostTransactionInput struct {
	TransactionType string
	ApplicationID   uint64
	UserID          uint64
	IdempotencyKey  string
	PaymentMethod   string
	Description     string
	Entries         []EntryInput
}

type PostedTransaction struct {
	ID             uint64          `json:"id"`
	TransactionRef string          `json:"transaction_ref"`
	TotalAmount    decimal.Decimal `json:"total_amount"`
	CreatedAt      time.Time       `json:"created_at"`
}

type LedgerEntryView struct {
	ID          uint64 `json:"id"`
	AccountCode string `json:"account_code"`
	AccountName string `json:"account_name"`
	AccountType string `json:"account_type"`
	EntryType   string `json:"entry_type"`
	Amount      string `json:"amount"`
}

type LedgerTransactionView struct {
	ID              uint64            `json:"id"`
	TransactionRef  string            `json:"transaction_ref"`
	TransactionType string            `json:"transaction_type"`
	ApplicationID   uint64            `json:"application_id"`
	UserID          uint64            `json:"user_id"`
	PaymentMethod   string            `json:"payment_method,omitempty"`
	Description     string            `json:"description"`
	TotalAmount     string            `json:"total_amount"`
	CreatedAt       time.Time         `json:"created_at"`
	Entries         []LedgerEntryView `json:"entries"`
}

type Service struct {
	db *sql.DB
}

func NewService(db *sql.DB) *Service {
	return &Service{db: db}
}

func LoanReceivableAccountCode(applicationID uint64) string {
	return fmt.Sprintf("LOAN_PRINCIPAL_RECEIVABLE:%d", applicationID)
}

// ValidateBalancedEntries verifies the double-entry accounting invariant before any DB write.
func ValidateBalancedEntries(entries []EntryInput) (decimal.Decimal, error) {
	if len(entries) < 2 {
		return decimal.Zero, ErrTooFewEntries
	}

	debitTotal := decimal.Zero
	creditTotal := decimal.Zero

	for _, e := range entries {
		amt := e.Amount.Round(2)
		if !amt.IsPositive() {
			return decimal.Zero, ErrInvalidEntryAmt
		}
		switch e.EntryType {
		case EntryDebit:
			debitTotal = debitTotal.Add(amt)
		case EntryCredit:
			creditTotal = creditTotal.Add(amt)
		default:
			return decimal.Zero, fmt.Errorf("invalid entry_type %q", e.EntryType)
		}
	}

	if !debitTotal.Equal(creditTotal) {
		return decimal.Zero, fmt.Errorf("%w (debits=%s, credits=%s)", ErrUnbalancedJournal, debitTotal, creditTotal)
	}

	return debitTotal.Round(2), nil
}

// EnsureLoanReceivableAccountTx idempotently creates the per-loan principal receivable account inside a tx.
func (s *Service) EnsureLoanReceivableAccountTx(ctx context.Context, tx *sql.Tx, applicationID, userID uint64, applicationRef string) (uint64, error) {
	code := LoanReceivableAccountCode(applicationID)
	name := fmt.Sprintf("Loan Principal Receivable (%s)", applicationRef)

	_, err := tx.ExecContext(
		ctx,
		`INSERT INTO ledger_accounts (account_code, account_name, account_type, application_id, user_id)
		 VALUES (?, ?, 'ASSET', ?, ?)
		 ON DUPLICATE KEY UPDATE account_name = VALUES(account_name)`,
		code, name, applicationID, userID,
	)
	if err != nil {
		return 0, fmt.Errorf("failed to ensure loan receivable account: %w", err)
	}

	return s.getAccountIDByCodeTx(ctx, tx, code)
}

func (s *Service) getAccountIDByCodeTx(ctx context.Context, tx *sql.Tx, code string) (uint64, error) {
	var id uint64
	err := tx.QueryRowContext(ctx, `SELECT id FROM ledger_accounts WHERE account_code = ? LIMIT 1`, code).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("ledger account %q not found: %w", code, err)
	}
	return id, nil
}

// PostTransactionTx writes a balanced double-entry journal atomically inside an existing SQL transaction.
func (s *Service) PostTransactionTx(ctx context.Context, tx *sql.Tx, in PostTransactionInput) (*PostedTransaction, error) {
	totalAmount, err := ValidateBalancedEntries(in.Entries)
	if err != nil {
		return nil, err
	}

	txnRef := fmt.Sprintf("TXN-%s", uuid.NewString()[:12])

	var idemParam any
	if in.IdempotencyKey != "" {
		idemParam = in.IdempotencyKey
	}
	var pmParam any
	if in.PaymentMethod != "" {
		pmParam = in.PaymentMethod
	}

	res, err := tx.ExecContext(
		ctx,
		`INSERT INTO ledger_transactions
		 (transaction_ref, transaction_type, application_id, user_id, idempotency_key, payment_method, description, total_amount)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		txnRef,
		in.TransactionType,
		in.ApplicationID,
		in.UserID,
		idemParam,
		pmParam,
		in.Description,
		totalAmount.StringFixed(2),
	)
	if err != nil {
		return nil, fmt.Errorf("insert ledger_transaction failed: %w", err)
	}

	txnIDInt, err := res.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("read ledger_transaction id failed: %w", err)
	}
	txnID := uint64(txnIDInt)

	for _, e := range in.Entries {
		accID, err := s.getAccountIDByCodeTx(ctx, tx, e.AccountCode)
		if err != nil {
			return nil, err
		}
		_, err = tx.ExecContext(
			ctx,
			`INSERT INTO ledger_entries (transaction_id, account_id, entry_type, amount)
			 VALUES (?, ?, ?, ?)`,
			txnID,
			accID,
			e.EntryType,
			e.Amount.Round(2).StringFixed(2),
		)
		if err != nil {
			return nil, fmt.Errorf("insert ledger_entry failed: %w", err)
		}
	}

	return &PostedTransaction{
		ID:             txnID,
		TransactionRef: txnRef,
		TotalAmount:    totalAmount,
		CreatedAt:      time.Now(),
	}, nil
}

// GetApplicationLedger returns all immutable transactions and their debit/credit entries for a loan.
func (s *Service) GetApplicationLedger(ctx context.Context, applicationID uint64) ([]LedgerTransactionView, error) {
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT id, transaction_ref, transaction_type, application_id, user_id,
		        COALESCE(payment_method, ''), description, total_amount, created_at
		 FROM ledger_transactions
		 WHERE application_id = ?
		 ORDER BY id DESC`,
		applicationID,
	)
	if err != nil {
		return nil, fmt.Errorf("query ledger_transactions failed: %w", err)
	}
	defer rows.Close()

	txns := make([]LedgerTransactionView, 0)
	txnIdx := make(map[uint64]int)

	for rows.Next() {
		var t LedgerTransactionView
		if err := rows.Scan(
			&t.ID, &t.TransactionRef, &t.TransactionType, &t.ApplicationID, &t.UserID,
			&t.PaymentMethod, &t.Description, &t.TotalAmount, &t.CreatedAt,
		); err != nil {
			return nil, err
		}
		t.Entries = make([]LedgerEntryView, 0)
		txnIdx[t.ID] = len(txns)
		txns = append(txns, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if len(txns) == 0 {
		return txns, nil
	}

	entryRows, err := s.db.QueryContext(
		ctx,
		`SELECT le.id, le.transaction_id, la.account_code, la.account_name, la.account_type, le.entry_type, le.amount
		 FROM ledger_entries le
		 JOIN ledger_accounts la ON la.id = le.account_id
		 JOIN ledger_transactions lt ON lt.id = le.transaction_id
		 WHERE lt.application_id = ?
		 ORDER BY le.id ASC`,
		applicationID,
	)
	if err != nil {
		return nil, fmt.Errorf("query ledger_entries failed: %w", err)
	}
	defer entryRows.Close()

	for entryRows.Next() {
		var e LedgerEntryView
		var txnID uint64
		if err := entryRows.Scan(
			&e.ID, &txnID, &e.AccountCode, &e.AccountName, &e.AccountType, &e.EntryType, &e.Amount,
		); err != nil {
			return nil, err
		}
		if idx, ok := txnIdx[txnID]; ok {
			txns[idx].Entries = append(txns[idx].Entries, e)
		}
	}

	return txns, entryRows.Err()
}
