package db

import (
	"context"
	"database/sql"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"ifritah/web-service-gin/pkg/observability"

	"github.com/XSAM/otelsql"
	"github.com/go-sql-driver/mysql"
	"go.opentelemetry.io/otel/attribute"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
)

const (
	defaultMaxOpenConns    = 25
	defaultMaxIdleConns    = 10
	defaultConnMaxLifetime = 5 * time.Minute
	defaultConnMaxIdleTime = 2 * time.Minute
)

// PoolConfig holds MySQL connection pool limits applied to *sql.DB.
type PoolConfig struct {
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
	ConnMaxIdleTime time.Duration
}

// PoolConfigFromEnv reads safe, env-overridable MySQL pool settings:
//   - DB_MAX_OPEN_CONNS (default 25)
//   - DB_MAX_IDLE_CONNS (default 10)
//   - DB_CONN_MAX_LIFETIME (default 5m; falls back to legacy DB_CONN_MAX_LIFETIME_SEC)
//   - DB_CONN_MAX_IDLE_TIME (default 2m; falls back to legacy DB_CONN_MAX_IDLE_SEC)
func PoolConfigFromEnv() PoolConfig {
	maxOpen := getEnvPositiveInt("DB_MAX_OPEN_CONNS", defaultMaxOpenConns)
	maxIdle := getEnvNonNegativeInt("DB_MAX_IDLE_CONNS", defaultMaxIdleConns)
	if maxIdle > maxOpen {
		maxIdle = maxOpen
	}
	return PoolConfig{
		MaxOpenConns:    maxOpen,
		MaxIdleConns:    maxIdle,
		ConnMaxLifetime: getEnvDuration("DB_CONN_MAX_LIFETIME", "DB_CONN_MAX_LIFETIME_SEC", defaultConnMaxLifetime),
		ConnMaxIdleTime: getEnvDuration("DB_CONN_MAX_IDLE_TIME", "DB_CONN_MAX_IDLE_SEC", defaultConnMaxIdleTime),
	}
}

// ApplyPoolConfig configures pool limits on db.
func ApplyPoolConfig(db *sql.DB, cfg PoolConfig) {
	if db == nil {
		return
	}
	db.SetMaxOpenConns(cfg.MaxOpenConns)
	db.SetMaxIdleConns(cfg.MaxIdleConns)
	db.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	db.SetConnMaxIdleTime(cfg.ConnMaxIdleTime)
}

// OpenInstrumented opens a MySQL *sql.DB wrapped with otelsql (SQLCommenter +
// db.system=mysql attributes) and applies pool limits, without pinging.
func OpenInstrumented(dsn, dbName string, pool PoolConfig) (*sql.DB, error) {
	attrs := []attribute.KeyValue{semconv.DBSystemMySQL}
	if dbName != "" {
		attrs = append(attrs, attribute.String("db.name", dbName))
	}
	db, err := otelsql.Open("mysql", dsn,
		otelsql.WithAttributes(attrs...),
		otelsql.WithSQLCommenter(true),
	)
	if err != nil {
		return nil, err
	}
	ApplyPoolConfig(db, pool)
	return db, nil
}

// Connect opens the tenant MySQL pool using legacy env vars (HOST, DBUSER, PASSWORD, DBNAME),
// instruments queries with otelsql, registers both OTel and Prometheus DB stats collectors,
// and verifies connectivity with a bounded ping.
func Connect() *sql.DB {
	loc, err := time.LoadLocation(getEnv("DB_TIMEZONE", "Asia/Riyadh"))
	if err != nil {
		slog.Error("invalid DB_TIMEZONE", slog.String("error", err.Error()))
		os.Exit(1)
	}

	cfg := mysql.NewConfig()
	cfg.User = os.Getenv("DBUSER")
	cfg.Passwd = os.Getenv("PASSWORD")
	cfg.Net = "tcp"
	cfg.Addr = os.Getenv("HOST")
	cfg.DBName = os.Getenv("DBNAME")
	cfg.AllowNativePasswords = true
	cfg.ParseTime = true
	cfg.Loc = loc
	cfg.Collation = "utf8mb4_unicode_ci"
	cfg.InterpolateParams = true   // single round-trip queries
	cfg.Timeout = 10 * time.Second // dial timeout
	cfg.ReadTimeout = 30 * time.Second
	cfg.WriteTimeout = 30 * time.Second
	cfg.Params = map[string]string{
		"time_zone": "'+03:00'", // server-side tz for NOW()
	}
	if os.Getenv("DB_TLS") == "true" {
		cfg.TLSConfig = "true"
	}

	pool := PoolConfigFromEnv()
	db, err := OpenInstrumented(cfg.FormatDSN(), cfg.DBName, pool)
	if err != nil {
		slog.Error("database open failed", slog.String("db_name", cfg.DBName), slog.String("error", err.Error()))
		os.Exit(1)
	}

	if err := observability.RegisterDBStats(db, cfg.DBName); err != nil {
		slog.Warn("database stats collector registration failed", slog.String("db_name", cfg.DBName), slog.String("error", err.Error()))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		slog.Error("database ping failed", slog.String("db_name", cfg.DBName), slog.String("error", err.Error()))
		os.Exit(1)
	}

	slog.Info("database connected",
		slog.String("service", observability.ServiceName()),
		slog.String("db_name", cfg.DBName),
		slog.Int("max_open_conns", pool.MaxOpenConns),
		slog.Int("max_idle_conns", pool.MaxIdleConns),
		slog.String("conn_max_lifetime", pool.ConnMaxLifetime.String()),
		slog.String("conn_max_idle_time", pool.ConnMaxIdleTime.String()),
	)
	return db
}

func getEnv(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func getEnvPositiveInt(k string, def int) int {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

func getEnvNonNegativeInt(k string, def int) int {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return def
}

func getEnvDuration(primaryKey, legacySecKey string, def time.Duration) time.Duration {
	if raw := strings.TrimSpace(os.Getenv(primaryKey)); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			return d
		}
		if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
			return time.Duration(secs) * time.Second
		}
	}
	if legacySecKey != "" {
		if raw := strings.TrimSpace(os.Getenv(legacySecKey)); raw != "" {
			if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
				return time.Duration(secs) * time.Second
			}
		}
	}
	return def
}

func CloseConnection(db *sql.DB) {
	defer db.Close()
}
