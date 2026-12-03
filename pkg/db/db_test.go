package db

import (
	"testing"
	"time"

	"ifritah/web-service-gin/pkg/observability"
)

func TestPoolConfigFromEnvDefaults(t *testing.T) {
	for _, k := range []string{
		"DB_MAX_OPEN_CONNS",
		"DB_MAX_IDLE_CONNS",
		"DB_CONN_MAX_LIFETIME",
		"DB_CONN_MAX_LIFETIME_SEC",
		"DB_CONN_MAX_IDLE_TIME",
		"DB_CONN_MAX_IDLE_SEC",
	} {
		t.Setenv(k, "")
	}

	cfg := PoolConfigFromEnv()
	if cfg.MaxOpenConns != 25 {
		t.Errorf("MaxOpenConns = %d; want 25", cfg.MaxOpenConns)
	}
	if cfg.MaxIdleConns != 10 {
		t.Errorf("MaxIdleConns = %d; want 10", cfg.MaxIdleConns)
	}
	if cfg.ConnMaxLifetime != 5*time.Minute {
		t.Errorf("ConnMaxLifetime = %s; want 5m", cfg.ConnMaxLifetime)
	}
	if cfg.ConnMaxIdleTime != 2*time.Minute {
		t.Errorf("ConnMaxIdleTime = %s; want 2m", cfg.ConnMaxIdleTime)
	}
}

func TestPoolConfigFromEnvOverridesAndClamping(t *testing.T) {
	t.Setenv("DB_MAX_OPEN_CONNS", "15")
	t.Setenv("DB_MAX_IDLE_CONNS", "30") // should clamp to maxOpen (15)
	t.Setenv("DB_CONN_MAX_LIFETIME", "10m")
	t.Setenv("DB_CONN_MAX_IDLE_TIME", "90s")

	cfg := PoolConfigFromEnv()
	if cfg.MaxOpenConns != 15 || cfg.MaxIdleConns != 15 {
		t.Fatalf("conns = (%d, %d); want (15, 15)", cfg.MaxOpenConns, cfg.MaxIdleConns)
	}
	if cfg.ConnMaxLifetime != 10*time.Minute || cfg.ConnMaxIdleTime != 90*time.Second {
		t.Fatalf("durations = (%s, %s); want (10m, 90s)", cfg.ConnMaxLifetime, cfg.ConnMaxIdleTime)
	}
}

func TestPoolConfigFromEnvLegacySecondFallbacks(t *testing.T) {
	t.Setenv("DB_CONN_MAX_LIFETIME", "")
	t.Setenv("DB_CONN_MAX_LIFETIME_SEC", "240")
	t.Setenv("DB_CONN_MAX_IDLE_TIME", "")
	t.Setenv("DB_CONN_MAX_IDLE_SEC", "45")

	cfg := PoolConfigFromEnv()
	if cfg.ConnMaxLifetime != 240*time.Second {
		t.Fatalf("ConnMaxLifetime = %s; want 240s", cfg.ConnMaxLifetime)
	}
	if cfg.ConnMaxIdleTime != 45*time.Second {
		t.Fatalf("ConnMaxIdleTime = %s; want 45s", cfg.ConnMaxIdleTime)
	}
}

func TestOpenInstrumentedAppliesPoolLimitsAndRegistersStats(t *testing.T) {
	pool := PoolConfig{
		MaxOpenConns:    25,
		MaxIdleConns:    10,
		ConnMaxLifetime: 5 * time.Minute,
		ConnMaxIdleTime: 2 * time.Minute,
	}
	sqlDB, err := OpenInstrumented("user:pass@tcp(127.0.0.1:3306)/tenant_test?parseTime=true", "tenant_test", pool)
	if err != nil {
		t.Fatalf("OpenInstrumented: %v", err)
	}
	defer sqlDB.Close()

	if stats := sqlDB.Stats(); stats.MaxOpenConnections != 25 {
		t.Fatalf("MaxOpenConnections = %d; want 25", stats.MaxOpenConnections)
	}
	if err := observability.RegisterDBStats(sqlDB, "tenant_test"); err != nil {
		t.Fatalf("RegisterDBStats: %v", err)
	}
}
