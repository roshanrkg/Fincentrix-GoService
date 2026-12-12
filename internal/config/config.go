package config

import (
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/joho/godotenv"
	"github.com/shopspring/decimal"
)

type Config struct {
	Port                string
	DBHost              string
	DBPort              string
	DBUser              string
	DBPassword          string
	DBName              string
	RedisAddr           string
	RedisStreamKey      string
	InternalServiceKey  string
	OverdueSweepEvery   time.Duration
	LateFeeFlat         decimal.Decimal
}

func Load() (*Config, error) {
	// Load .env if present (non-fatal if running with injected env vars)
	_ = godotenv.Load()

	sweepSec := getEnvInt("OVERDUE_SWEEP_INTERVAL_SECONDS", 300)
	if sweepSec < 10 {
		sweepSec = 10
	}

	lateFeeStr := getEnv("LATE_FEE_FLAT", "250.00")
	lateFee, err := decimal.NewFromString(lateFeeStr)
	if err != nil || lateFee.IsNegative() {
		return nil, fmt.Errorf("invalid LATE_FEE_FLAT value %q: %w", lateFeeStr, err)
	}

	redisHost := getEnv("REDIS_HOST", "127.0.0.1")
	redisPort := getEnv("REDIS_PORT", "6379")

	cfg := &Config{
		Port:               getEnv("PORT", "4000"),
		DBHost:             getEnv("DB_HOST", "127.0.0.1"),
		DBPort:             getEnv("DB_PORT", "3306"),
		DBUser:             getEnv("DB_USER", "root"),
		DBPassword:         os.Getenv("DB_PASSWORD"),
		DBName:             getEnv("DB_NAME", "fincentrix"),
		RedisAddr:          fmt.Sprintf("%s:%s", redisHost, redisPort),
		RedisStreamKey:     getEnv("REDIS_STREAM_KEY", "fincentrix:ledger:events"),
		InternalServiceKey: getEnv("INTERNAL_SERVICE_KEY", "fincentrix_internal_ledger_secret_2026"),
		OverdueSweepEvery:  time.Duration(sweepSec) * time.Second,
		LateFeeFlat:        lateFee.Round(2),
	}

	return cfg, nil
}

func (c *Config) MySQLDSN() string {
	return fmt.Sprintf(
		"%s:%s@tcp(%s:%s)/%s?parseTime=true&loc=Local&multiStatements=false&charset=utf8mb4",
		c.DBUser, c.DBPassword, c.DBHost, c.DBPort, c.DBName,
	)
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func getEnvInt(key string, fallback int) int {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return n
}
