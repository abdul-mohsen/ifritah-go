package main

import (
	"context"
	"errors"
	"fmt"
	"ifritah/web-service-gin/pkg/buildinfo"
	dbconn "ifritah/web-service-gin/pkg/db"
	db "ifritah/web-service-gin/pkg/db/gen"
	"ifritah/web-service-gin/pkg/handlers"
	"ifritah/web-service-gin/pkg/observability"
	"ifritah/web-service-gin/pkg/outbox"

	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gin-contrib/cache"
	"github.com/gin-contrib/cache/persistence"

	"github.com/gin-gonic/gin"
	"github.com/joho/godotenv"
)

func main() {
	// .env is optional — production reads env from the container/runtime.
	if err := godotenv.Load(); err != nil {
		// Log after observability.Init configures structured JSON slog.
		_ = err
	}

	shutdownTelemetry, err := observability.Init(context.Background())
	if err != nil {
		slog.Error("failed to initialize observability", slog.String("error", err.Error()))
		os.Exit(1)
	}
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdownTelemetry(shutCtx); err != nil {
			slog.Warn("telemetry shutdown error", slog.String("error", err.Error()))
		}
	}()

	DB := dbconn.Connect()
	defer DB.Close()
	if err := observability.RegisterOutboxQueueCollector(DB); err != nil {
		slog.Warn("outbox queue collector registration failed", slog.String("error", err.Error()))
	}
	queries := db.New(DB)

	tenantKey, err := handlers.LoadTenantKey(context.Background(), queries)
	if err != nil {
		slog.Error("failed to load tenant key", slog.String("error", err.Error()))
		os.Exit(1)
	}
	observability.SetTenantID(tenantKey)

	pub, err := handlers.NewZATCAPublisher(tenantKey)
	if err != nil {
		slog.Error("failed to initialize ZATCA publisher", slog.String("error", err.Error()))
		os.Exit(1)
	}
	defer pub.Close()

	handlers.EnvSetup()
	h := handlers.New(DB, queries, pub)

	host, _ := os.Hostname()
	drainer, drainInterval, err := outbox.DrainerFromEnv(DB, pub, fmt.Sprintf("%s-%d", host, os.Getpid()))
	if err != nil {
		slog.Error("failed to initialize outbox drainer", slog.String("error", err.Error()))
		os.Exit(1)
	}
	drainCtx, stopDrainer := context.WithCancel(context.Background())
	defer stopDrainer()
	go drainer.Run(drainCtx, drainInterval)

	router := gin.New()
	store := persistence.NewInMemoryStore(time.Second)
	router.Use(
		observability.RequestIDMiddleware(),
		observability.TracingMiddleware(observability.ServiceName()),
		observability.StructuredLoggerMiddleware(),
		observability.RecoveryMiddleware(),
	)

	// Liveness probe used by Docker HEALTHCHECK and ops tooling.
	router.GET("/healthz", func(c *gin.Context) {
		c.JSON(200, gin.H{"status": "ok"})
	})
	router.GET("/version", gin.WrapF(buildinfo.Handler()))
	router.GET("/metrics", observability.MetricsHandlerFromEnv())

	authorized := router.Group(os.Getenv("BASEURL"))
	authorized.Use(handlers.JWTVerifyMiddleware)
	{
		// Convenience aliases for role-gated routes.
		admin := handlers.RequireAdmin()
		mgr := handlers.RequireManagerOrAbove()

		// ── Suppliers (employees can read/create, manager+ can edit/delete) ──
		authorized.POST("supplier/all", h.GetAllSupplier)
		authorized.GET("supplier/search", h.SearchSuppliers)
		authorized.GET("supplier/ledger", h.GetSupplierLedger)
		authorized.GET("supplier/:id", h.GetSupplier)
		authorized.POST("supplier", h.AddSupplier)
		authorized.PUT("supplier/:id", mgr, h.EditSupplier)
		authorized.DELETE("supplier/:id", mgr, h.DeleteSupplier)

		// ── Companies (read for everyone, edit admin-only) ─────────────
		authorized.GET("company/all", h.GetAllCompanies)
		authorized.GET("company", h.GetCompany)
		authorized.PUT("company", admin, h.UpdateCompany)

		// ── VIN / car_part lookups (any auth) ──────────────────────────
		authorized.GET("vin/car/info/:vin", h.GetCarInfoByVin)
		authorized.GET("vin/car/:vin", h.GetCarsByVin)
		authorized.POST("vin/part/details/:vin", h.GetPartByVinDetails)
		authorized.POST("vin/part/:vin", h.GetPartByVin)
		authorized.GET("vin/car/csv/:vin", h.DownloadAllVinPartCSV)
		authorized.GET("vin/all", h.GetAllCachedVin)
		authorized.GET("vin/no_cache/:vin", h.SearchByVinSkipCache)
		authorized.GET("vin/:vin", h.SearchByVin)
		authorized.GET("car_part/:id", h.GetAllCachedVin)

		// ── Bills (delete is manager+) ─────────────────────────────────
		authorized.GET("bill/:id", h.GetBillDetail)
		authorized.GET("bill/pdf/:id", h.GetBillPDF)
		authorized.POST("bill/all", h.GetBills)
		authorized.POST("bill", h.AddBill)
		authorized.POST("bill/:id/whatsapp", h.SendBillWhatsApp)
		authorized.PUT("bill/:id", h.SubmitDraftBill)
		authorized.DELETE("bill/:id", mgr, h.DeleteBillDetail)

		authorized.GET("credit_bill/:id", h.GetBillCreditDetail)
		authorized.GET("bill/credit/pdf/:id", h.GetCreditBillPDF)
		authorized.POST("bill/credit", h.CreditBill)

		// ── Purchase Bills (delete & receipt-tracking are manager+) ────
		authorized.POST("purchase_bill/duplicate-check", h.CheckPurchaseBillDuplicate)
		authorized.GET("purchase_bill/:id", h.GetPurchaseBillDetail)
		authorized.POST("purchase_bill", h.AddPurchaseBill)
		authorized.POST("purchase_bill/all", h.GetAllPurchaseBill)
		authorized.PUT("purchase_bill/:id", h.UpdatePurchaseBill)
		authorized.DELETE("purchase_bill/:id", mgr, h.DeletePurchaseBillDetail)

		// ── Products (delete is manager+) ──────────────────────────────
		authorized.POST("product/search", h.SearchProducts)
		authorized.GET("product/:id", h.GetProduct)
		authorized.POST("product/all", h.GetAllProducts)
		authorized.POST("product", h.AddQuantity)
		authorized.PUT("product/:id", h.UpdateProduct)
		authorized.DELETE("product/:id", mgr, h.DeleteProduct)

		// ── Clients (delete is manager+) ───────────────────────────────
		authorized.GET("client/:id", h.GetClient)
		authorized.POST("client/all", h.GetAllClient)
		authorized.POST("client", h.CreateClient)
		authorized.PUT("client/:id", h.UpdateClient)
		authorized.DELETE("client/:id", mgr, h.DeleteClient)

		// ── Branches (write is admin-only) ─────────────────────────────
		authorized.POST("branch/all", h.ListBranches)
		authorized.GET("branch/:id", h.GetBranch)
		authorized.POST("branch", admin, h.CreateBranch)
		authorized.PUT("branch/:id", admin, h.UpdateBranch)
		authorized.DELETE("branch/:id", admin, h.DeleteBranch)

		// ── Branch ZATCA Config (admin-only writes) ────────────────────
		authorized.GET("branch/:id/zatca", h.GetBranchZatcaConfig)
		authorized.PUT("branch/:id/zatca", admin, h.UpdateBranchZatcaConfig)
		authorized.POST("branch/:id/zatca/onboard", admin, h.OnboardBranchZatca)

		// ── Stores (write is admin-only) ───────────────────────────────
		authorized.GET("stores/all", h.GetStores)
		authorized.POST("stores/all", h.GetStores)
		authorized.GET("store/:id", h.GetStore)
		authorized.POST("store", admin, h.CreateStore)
		authorized.PUT("store/:id", admin, h.UpdateStore)
		authorized.DELETE("store/:id", admin, h.DeleteStore)

		// ── Settings (read for everyone, write admin-only) ─────────────
		authorized.GET("settings", h.GetSettings)
		authorized.PUT("settings", admin, h.UpdateSettings)

		// ── Stock / Inventory (any auth) ───────────────────────────────
		authorized.POST("stock/adjust", h.StockAdjust)
		authorized.POST("stock/check", h.StockCheck)
		authorized.GET("stock/movements/:product_id", h.GetStockMovements)
		authorized.GET("stock/enforcement", h.GetStockEnforcement)

		// ── Notifications (config writes admin-only) ───────────────────
		authorized.GET("notification", h.GetNotifications)
		authorized.GET("notification/config", h.GetNotificationConfig)
		authorized.PUT("notification/config", admin, h.UpdateNotificationConfig)
		authorized.PUT("notification/:id/read", h.MarkNotificationRead)
		authorized.PUT("notification/read-all", h.MarkAllNotificationsRead)

		// ── Dashboard (any auth, read-only) ────────────────────────────
		authorized.GET("dashboard", h.GetDashboard)
		authorized.GET("dashboard/analytics", h.GetDashboardAnalytics)
		authorized.GET("dashboard/compare", h.GetDashboardCompare)

		authorized.GET("part/type", cache.CachePage(store, time.Minute*60*24, h.GetPartType))
		authorized.POST("part/", h.GetPart)

		// ── File uploads (delete manager+) ─────────────────────────────
		authorized.POST("upload", h.UploadFile)
		authorized.GET("files/:key", h.DownloadFile)
		authorized.DELETE("files/:key", mgr, h.DeleteFile)

		// ── Orders (delete manager+) ───────────────────────────────────
		authorized.POST("order/all", h.GetOrders)
		authorized.GET("order/:id", h.GetOrder)
		authorized.POST("order", h.CreateOrder)
		authorized.PUT("order/:id", h.UpdateOrder)
		authorized.DELETE("order/:id", mgr, h.DeleteOrder)

		// ── Cash Vouchers (approve/post/delete manager+) ───────────────
		authorized.POST("cash_voucher/all", h.ListCashVouchers)
		authorized.GET("cash_voucher/summary", h.GetCashVoucherSummary)
		authorized.GET("cash_voucher/:id", h.GetCashVoucher)
		authorized.POST("cash_voucher", h.CreateCashVoucher)
		authorized.PUT("cash_voucher/:id", h.UpdateCashVoucher)
		authorized.DELETE("cash_voucher/:id", mgr, h.DeleteCashVoucher)
		authorized.POST("cash_voucher/:id/approve", mgr, h.ApproveCashVoucher)
		authorized.POST("cash_voucher/:id/post", mgr, h.PostCashVoucher)

		// ── Supplier Report ────────────────────────────────────────────
		authorized.GET("supplier/:id/report", h.GetSupplierReport)
		authorized.GET("supplier/report/multi", h.GetMultiSupplierReport)

		// ── Purchase Bill Receipt Tracking (manager+) ──────────────────
		authorized.PUT("purchase_bill/:id/received", mgr, h.MarkBillReceived)
		authorized.DELETE("purchase_bill/:id/received", mgr, h.UnmarkBillReceived)

		// ── Self profile (any auth) ────────────────────────────────────
		authorized.GET("users/me", h.GetMe)

		// ── User management (admin-only) ───────────────────────────────
		authorized.POST("user/all", admin, h.ListUsers)
		authorized.GET("user/:id", admin, h.GetUserByID)
		authorized.POST("user", admin, h.CreateUser)
		authorized.PUT("user/:id", admin, h.UpdateUser)
		authorized.DELETE("user/:id", admin, h.DeleteUser)
		authorized.POST("user/:id/password", admin, h.AdminResetUserPassword)

		// ── ZATCA submission monitor (admin only) ──────────────────────
		authorized.GET("zatca/monitor/stats", admin, h.ZatcaMonitorStats)
		authorized.GET("zatca/monitor/branches", admin, h.ZatcaMonitorBranches)
		authorized.GET("zatca/monitor/submissions", admin, h.ZatcaMonitorSubmissions)
		authorized.GET("zatca/outbox/dead-lettered", admin, h.ListZatcaDeadLetterOutbox)
		authorized.GET("zatca/outbox/:event_id/recovery-audit", admin, h.ListZatcaOutboxRecoveryAudit)
		authorized.POST("zatca/outbox/:event_id/replay", admin, h.ReplayZatcaOutbox)

		// ── Business Audit Trail (read-only, admin only) ───────────────
		authorized.GET("audit-logs", admin, h.ListAuditLogs)
	}

	nonAuthGroup := router.Group(os.Getenv("BASEURL"))
	{
		nonAuthGroup.POST("register", h.Register)
		nonAuthGroup.POST("login", h.Login)
		nonAuthGroup.POST("refresh", h.Refresh)
		nonAuthGroup.POST("forgot-password", h.ForgotPassword)
		nonAuthGroup.POST("reset-password", h.ResetPassword)
	}

	port := os.Getenv("SERVER_PORT")
	if port == "" {
		slog.Error("SERVER_PORT env var is required")
		os.Exit(1)
	}
	// Bind on all interfaces so the container's mapped port works.
	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           router,
		ReadHeaderTimeout: 15 * time.Second,
	}

	sigCtx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	errCh := make(chan error, 1)
	go func() {
		slog.Info("server listening",
			slog.String("service", observability.ServiceName()),
			slog.String("tenant_id", tenantKey),
			slog.String("port", port),
		)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		if err != nil {
			slog.Error("server failed", slog.String("error", err.Error()))
			os.Exit(1)
		}
	case <-sigCtx.Done():
		slog.Info("shutting down server")
		stopDrainer()
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutCtx); err != nil {
			slog.Warn("server shutdown error", slog.String("error", err.Error()))
		}
	}
}
