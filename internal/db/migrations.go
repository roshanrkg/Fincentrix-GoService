package db

import (
	"context"
	"database/sql"
	"fmt"
)

// RunMigrations creates all ledger & EMI tables owned exclusively by fincentrix-ledger
// and seeds the core system chart of accounts idempotently.
func RunMigrations(ctx context.Context, conn *sql.DB) error {
	statements := []string{
		`CREATE TABLE IF NOT EXISTS ledger_accounts (
			id BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
			account_code VARCHAR(100) NOT NULL UNIQUE,
			account_name VARCHAR(150) NOT NULL,
			account_type ENUM('ASSET', 'LIABILITY', 'INCOME', 'EXPENSE', 'EQUITY') NOT NULL,
			application_id BIGINT UNSIGNED NULL,
			user_id BIGINT UNSIGNED NULL,
			currency CHAR(3) NOT NULL DEFAULT 'INR',
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			INDEX idx_ledger_accounts_app (application_id),
			INDEX idx_ledger_accounts_user (user_id)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;`,

		`CREATE TABLE IF NOT EXISTS ledger_transactions (
			id BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
			transaction_ref VARCHAR(64) NOT NULL UNIQUE,
			transaction_type ENUM('DISBURSAL', 'EMI_PAYMENT', 'LATE_FEE', 'ADJUSTMENT') NOT NULL,
			application_id BIGINT UNSIGNED NOT NULL,
			user_id BIGINT UNSIGNED NOT NULL,
			idempotency_key VARCHAR(128) NULL UNIQUE,
			payment_method VARCHAR(50) NULL,
			description VARCHAR(255) NOT NULL,
			total_amount DECIMAL(15,2) NOT NULL,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			INDEX idx_ledger_txn_app (application_id),
			INDEX idx_ledger_txn_user (user_id)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;`,

		`CREATE TABLE IF NOT EXISTS ledger_entries (
			id BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
			transaction_id BIGINT UNSIGNED NOT NULL,
			account_id BIGINT UNSIGNED NOT NULL,
			entry_type ENUM('DEBIT', 'CREDIT') NOT NULL,
			amount DECIMAL(15,2) NOT NULL,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			CONSTRAINT fk_ledger_entries_txn FOREIGN KEY (transaction_id) REFERENCES ledger_transactions(id) ON DELETE RESTRICT,
			CONSTRAINT fk_ledger_entries_acc FOREIGN KEY (account_id) REFERENCES ledger_accounts(id) ON DELETE RESTRICT,
			INDEX idx_ledger_entries_txn (transaction_id),
			INDEX idx_ledger_entries_acc (account_id)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;`,

		`CREATE TABLE IF NOT EXISTS emi_schedules (
			id BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
			application_id BIGINT UNSIGNED NOT NULL,
			application_ref VARCHAR(64) NOT NULL,
			user_id BIGINT UNSIGNED NOT NULL,
			installment_no INT NOT NULL,
			due_date DATE NOT NULL,
			opening_balance DECIMAL(15,2) NOT NULL,
			emi_amount DECIMAL(15,2) NOT NULL,
			principal_component DECIMAL(15,2) NOT NULL,
			interest_component DECIMAL(15,2) NOT NULL,
			late_fee DECIMAL(15,2) NOT NULL DEFAULT 0.00,
			closing_balance DECIMAL(15,2) NOT NULL,
			status ENUM('PENDING', 'PAID', 'OVERDUE') NOT NULL DEFAULT 'PENDING',
			paid_at DATETIME NULL,
			ledger_txn_id BIGINT UNSIGNED NULL,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
			UNIQUE KEY uq_emi_app_installment (application_id, installment_no),
			INDEX idx_emi_user (user_id),
			INDEX idx_emi_status_due (status, due_date),
			CONSTRAINT fk_emi_ledger_txn FOREIGN KEY (ledger_txn_id) REFERENCES ledger_transactions(id) ON DELETE SET NULL
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;`,

		`CREATE TABLE IF NOT EXISTS idempotency_keys (
			id BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
			idempotency_key VARCHAR(128) NOT NULL UNIQUE,
			endpoint VARCHAR(150) NOT NULL,
			request_hash CHAR(64) NOT NULL,
			status_code INT NOT NULL,
			response_body LONGTEXT NOT NULL,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;`,
	}

	for i, stmt := range statements {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("migration %d failed: %w", i+1, err)
		}
	}

	// Seed core system accounts
	systemAccounts := []struct {
		Code string
		Name string
		Type string
	}{
		{"PLATFORM_CASH", "Fincentrix Platform Settlement Cash", "ASSET"},
		{"INTEREST_INCOME", "Loan Interest Revenue", "INCOME"},
		{"LATE_FEE_INCOME", "Late Payment Penalty Revenue", "INCOME"},
	}

	for _, acc := range systemAccounts {
		_, err := conn.ExecContext(
			ctx,
			`INSERT INTO ledger_accounts (account_code, account_name, account_type)
			 VALUES (?, ?, ?)
			 ON DUPLICATE KEY UPDATE account_name = VALUES(account_name)`,
			acc.Code, acc.Name, acc.Type,
		)
		if err != nil {
			return fmt.Errorf("seed system account %s failed: %w", acc.Code, err)
		}
	}

	return nil
}
