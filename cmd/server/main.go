package main

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/labstack/echo/v5/middleware"

	"paperly/internal/api"
	"paperly/internal/auth"
	"paperly/internal/backup"
	"paperly/internal/config"
	"paperly/internal/domain"
	"paperly/internal/health"
	httpmw "paperly/internal/http/middleware"
	"paperly/internal/maintenance"
	"paperly/internal/repository"
	"paperly/internal/seed"
	"paperly/internal/service"
	"paperly/internal/storage"
	"paperly/internal/system"
	"paperly/internal/web"
	"paperly/internal/worker"
)

// Injected at build time via -ldflags "-X main.version=... -X main.buildTime=...", see Makefile.
var (
	version   = "dev"
	buildTime = "unknown"
)

func cleanStaleTemp(ctx context.Context, tasks *repository.TaskRepoSQLite, dir string) error {
	root := storage.TempTaskDir(dir, "")
	for _, path := range []string{filepath.Join(dir, "assets"), root} {
		st, err := os.Lstat(path)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if !st.IsDir() {
			return fmt.Errorf("invalid staging directory: %s", path)
		}
	}
	dirs, err := tasks.UnfinishedReorderDirs(ctx)
	if err != nil {
		return err
	}
	keep := make(map[string]bool, len(dirs))
	for _, rel := range dirs {
		keep[filepath.Clean(rel)] = true
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	cutoff := time.Now().Add(-24 * time.Hour)
	for _, entry := range entries {
		name := entry.Name()
		token := strings.TrimSuffix(name, ".done")
		if !entry.IsDir() || len(token) != 32 || keep[filepath.FromSlash(storage.TempTaskRel(name))] {
			continue
		}
		if _, err := hex.DecodeString(token); err != nil {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.ModTime().Before(cutoff) {
			if err := os.RemoveAll(filepath.Join(root, name)); err != nil {
				return err
			}
		}
	}
	return nil
}

func main() {
	// main init failure may panic (AGENTS.md F11: panic allowed only for main init).
	logger := newLogger(os.Stderr)
	slog.SetDefault(logger)

	printBanner()

	ctx := context.Background()

	// Runtime config: environment variables -> strongly typed struct. Only "misconfigured" fails at
	// startup (config.Load contract).
	cfgC, err := config.Load()
	if err != nil {
		panic(fmt.Errorf("load config: %w", err))
	}
	dataDir := cfgC.DataDir
	addr := cfgC.Addr
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		panic(fmt.Errorf("create data dir: %w", err))
	}
	dbPath := filepath.Join(dataDir, "paperly.db")

	db, err := repository.Open(ctx, dbPath)
	if err != nil {
		panic(fmt.Errorf("open database: %w", err))
	}
	defer func() {
		if err := db.Close(); err != nil {
			logger.Error("close database", "error", err)
		}
	}()
	logger.Info("database opened", "path", dbPath)

	e := echo.New()
	e.Logger = logger

	// Middleware order follows AGENTS.md: Recover -> Logger -> CORS -> (JWT ->) Validator -> Handler.
	// The single binary serves frontend and backend from the same origin, so no CORS is needed;
	// during development frontend/dev-proxy.ts performs same-origin reverse proxying.
	e.Use(middleware.Recover())
	// Access log: Echo v5's RequestLogger emits through the standard-library slog logger.
	e.Use(middleware.RequestLoggerWithConfig(middleware.RequestLoggerConfig{
		LogLatency:  true,
		LogMethod:   true,
		LogURI:      true,
		LogStatus:   true,
		LogRemoteIP: true,
		LogValuesFunc: func(_ *echo.Context, v middleware.RequestLoggerValues) error {
			if v.Error != nil || v.Status >= http.StatusInternalServerError {
				logger.Error("request error",
					"method", v.Method,
					"uri", v.URI,
					"status", v.Status,
					"latency", v.Latency,
					"remote_ip", v.RemoteIP,
					"error", v.Error,
				)
				return nil
			}
			logger.Info("request",
				"method", v.Method,
				"uri", v.URI,
				"status", v.Status,
				"latency", v.Latency,
			)
			return nil
		},
	}))

	// Dependency injection: repository (implements domain interfaces) -> service (depends on domain
	// interfaces) -> api.
	kidRepo := repository.NewKidRepoSQLite(db)
	examRepo := repository.NewExamRepoSQLite(db)
	// The wake signal turns an enqueue into an immediate Worker wakeup; the Worker
	// keeps a 30s fallback poll, so a dropped signal is safe. Constructed once and
	// injected into every repository that enqueues tasks (plain Insert + the
	// same-transaction page-reorder enqueue).
	wake := worker.NewWakeSignal()
	pageRepo := repository.NewPageRepoSQLite(db).WithNotifier(wake)
	// Image settings: loaded from disk into memory at startup, zero disk IO on the upload hot path;
	// UI changes are written back to config.json.
	imageSettings := service.NewImageSettings(cfgC.Image, config.DefaultPath())
	// Upload gate: concurrency + queue sized by the host memory tier (protects
	// low-memory hosts from OOM while leaving high-memory hosts unlimited).
	uploadGate := system.NewUploadGate(system.Tier())
	imageSettingsHandler := api.NewImageSettingsHandler(imageSettings)

	// subjects dictionary (seed import + read/write endpoints: adding/removing user subjects
	// on the settings page).
	subjectRepo := repository.NewSubjectRepoSQLite(db)
	// kid_subjects: per-kid subject whitelist (kid editor / upload page filtering).
	kidSubjectRepo := repository.NewKidSubjectRepoSQLite(db)
	// Atomic "profile + subjects" write path: create/update a kid and replace its
	// kid_subjects whitelist in one transaction (db implements domain.TxManager).
	kidSvc := service.NewKidService(kidRepo, db, subjectRepo, kidSubjectRepo)
	kidHandler := api.NewKidHandler(kidSvc)
	subjectSvc := service.NewSubjectServiceWithKids(subjectRepo, kidRepo, kidSubjectRepo).WithTxManager(db)
	subjectHandler := api.NewSubjectHandler(subjectSvc)
	kidSubjectSvc := service.NewKidSubjectService(kidRepo, subjectRepo, kidSubjectRepo, db)
	kidSubjectHandler := api.NewKidSubjectHandler(kidSubjectSvc)

	// knowledge_points (settings page "knowledge point management", a one-level tree grouped
	// by subject).
	kpRepo := repository.NewKnowledgePointRepoSQLite(db)
	kpSvc := service.NewKnowledgePointService(kpRepo, subjectRepo)
	kpHandler := api.NewKnowledgePointHandler(kpSvc)

	// tasks (settings page "async & background queues": view / retry / clear finished).
	taskRepo := repository.NewTaskRepoSQLite(db).WithNotifier(wake)
	taskSvc := service.NewTaskService(taskRepo)
	taskHandler := api.NewTaskHandler(taskSvc)

	// users (parent accounts: display name + entry PIN). On first startup onboarding guides
	// registering the first parent instead of auto-creating an account.
	userRepo := repository.NewUserRepoSQLite(db)
	userSvc := service.NewUserService(userRepo)
	userHandler := api.NewUserHandler(userSvc)

	// Auth skeleton: the JWT key is generated on first startup (jwt.key, 0600) and read into memory.
	// Login/middleware/new endpoints all reuse the same Store; the key never reaches logs or DTOs.
	jwtStore, err := auth.LoadOrCreate(dataDir)
	if err != nil {
		panic(fmt.Errorf("init jwt key: %w", err))
	}
	logger.Info("jwt key ready", "path", filepath.Join(dataDir, auth.KeyName))
	authSvc := service.NewAuthService(userRepo, kidRepo, jwtStore)
	requireAny := httpmw.RequireAnyAudience(logger, jwtStore, authSvc)
	requireParent := httpmw.RequireAudience(logger, jwtStore, authSvc, httpmw.AudienceParent)
	requireKid := httpmw.RequireAudience(logger, jwtStore, authSvc, httpmw.AudienceKid)
	// /api/me* is a single group with three entries split by token audience; constructor params are
	// (requireAny, requireParent).
	authHandler := api.NewAuthHandler(authSvc, requireAny, requireParent)

	// First-start onboarding + subject dictionary import; fail startup with an
	// actionable error when no usable subject dictionary exists.
	if err := ensureSubjectDictionary(ctx, dataDir, subjectRepo, logger); err != nil {
		panic(fmt.Errorf("init subjects: %w", err))
	}

	// Ops (backup / health check / import / daily maintenance).
	// The four services share one set of library-level repositories: system_metrics is the sole
	// persistence site for global observable counters.
	opsRepo := repository.NewOpsRepoSQLite(db)
	metricRepo := repository.NewSystemMetricRepoSQLite(db)
	cursorRepo := repository.NewMaintenanceCursorRepoSQLite(db)

	// First-start onboarding (/welcome): state determination + one-time completion marker
	// (cursors.onboarding_done). Depends on cursorRepo (completion marker) and
	// userRepo/kidRepo (combined check that both entities are non-empty).
	onboardingSvc := service.NewOnboardingService(userRepo, kidRepo, cursorRepo)
	onboardingHandler := api.NewOnboardingHandler(onboardingSvc, authSvc)

	// When onboarding is incomplete, the four users/kids setup paths are allowed anonymously
	// (Welcome first-start guide); all other requests and post-onboarding behavior are unchanged and
	// still gated by auth. See the middleware comment for fail-closed.
	onbBypass := httpmw.WithOnboardingBypass(logger, requireParent, onboardingSvc)
	// Same bypass but gated by requireAny (parent or kid): the subject dictionary is
	// read by both sides, so its post-onboarding auth must stay requireAny while still
	// allowing the anonymous GET /api/subjects the onboarding kid form needs.
	onbBypassAny := httpmw.WithOnboardingBypass(logger, requireAny, onboardingSvc)

	backupSvc := backup.NewService(opsRepo, metricRepo, dataDir)
	examSvc := service.NewExamService(examRepo, pageRepo, dataDir, imageSettings).
		WithTxManager(db).WithAssetLock(&backupSvc.AssetLock)
	// Built after authSvc: the summary endpoints resolve the author's display name
	// via AuthService (parent nickname / kid name) when signing an appended segment.
	examHandler := api.NewExamHandler(examSvc, uploadGate, authSvc)
	healthSvc := health.NewService(opsRepo, metricRepo, cursorRepo, dataDir, backupSvc.List)
	systemOpsSvc := service.NewSystemOpsService(opsRepo, cursorRepo)
	adminHandler := api.NewAdminHandler(backupSvc, healthSvc, systemOpsSvc, dataDir)

	// Home aggregate metrics: four truth cards for exams/database/storage/health.
	// Backup time is injected via LastBackupAtFunc — the metrics layer does not depend on the
	// backup package.
	metricsSvc := service.NewMetricsService(opsRepo, metricRepo, healthSvc, backupSvc.LastBackupAt, dataDir)
	metricsHandler := api.NewMetricsHandler(metricsSvc, requireAny, requireParent)

	// Home business aggregates (4 KPI cards / upload persistence / latest archive per subject /
	// subject distribution).
	// **Scoped to a single kid**: the parent side passes kid_id (defaults to the first active kid);
	// the student side uses /kid/dashboard (kid_id taken from JWT claims) — both sides share the same
	// Build, so parent/student seeing identical numbers is guaranteed by "sharing one construction
	// path" rather than manually aligning two separate computations.
	dashboardRepo := repository.NewDashboardRepoSQLite(db)
	dashboardSvc := service.NewDashboardService(dashboardRepo, kidRepo, nil)
	dashboardHandler := api.NewDashboardHandler(dashboardSvc)

	// Notification center (messages table): family-level for parents, narrowed by kid_id for students.
	// The same MessageService serves both sides; only the "recipient boundary" differs — splitting it
	// into two services would eventually let the two sides' validation rules drift.
	messageRepo := repository.NewMessageRepoSQLite(db)
	messageSvc := service.NewMessageService(messageRepo)
	messageHandler := api.NewMessageHandler(messageSvc)
	// Kid invite flow: anonymous invite code verification / setting a PIN issues a kid JWT directly.
	// Built-in per-IP rate limiting; access_code is only consumed, never logged.
	inviteHandler := api.NewKidInviteHandler(authSvc)

	// Async infrastructure wiring.
	// Daily maintenance scheduler + background task Worker share one set of narrow interface
	// implementations; main only assembles, never implements. Both run as resident goroutines and
	// exit gracefully with runCtx (process signals).
	maintenanceSvc := maintenance.NewService(metricRepo, opsRepo, taskRepo, kidRepo, opsRepo, dataDir, logger)
	maintenanceScheduler := maintenance.NewScheduler(maintenanceSvc, cursorRepo, logger)

	taskWorker := worker.Deps{
		AssetLock: &backupSvc.AssetLock,
		Log:       logger,
		DataDir:   dataDir,
		Tasks:     taskRepo,
		Wake:      wake.Wake(),
		Kids:      kidRepo,
		Backup: worker.BackupRunnerFunc(func(ctx context.Context, taskID int64) error {
			_, _, err := backupSvc.CreateAutomatic(ctx, taskID)
			return err
		}),
		Notify: messageSvc,
		Pages:  pageRepo,
	}

	// Health check: real liveness probe — reads schema_version.display_tag to confirm both the
	// connection and the schema are ready.
	e.GET("/health", func(c *echo.Context) error {
		displayTag, err := db.Health(c.Request().Context())
		if err != nil {
			logger.Error("health probe failed", "error", err)
			return c.JSON(http.StatusInternalServerError, map[string]any{
				"status":    "error",
				"db_status": "error",
				"detail":    err.Error(),
			})
		}
		return c.JSON(http.StatusOK, map[string]any{
			"status":         "ok",
			"db_status":      "ok",
			"schema_version": repository.SchemaVersionBaseline(),
			"spec_version":   displayTag,
		})
	})

	// Business API (login sessions use JWT, see the authHandler wiring above; full UI auth is P2).
	apiGroup := e.Group("/api")
	{
		g := apiGroup.Group("", onbBypass)
		kidHandler.RegisterRoutes(g)
		kidSubjectHandler.RegisterRoutes(g)
	}
	{
		g := apiGroup.Group("", requireAny)
		examHandler.RegisterRoutes(g)
	}
	{
		g := apiGroup.Group("", onbBypassAny)
		subjectHandler.RegisterRoutes(g)
	}
	{
		g := apiGroup.Group("", requireParent)
		adminHandler.RegisterRoutes(g)
	}
	metricsHandler.RegisterRoutes(apiGroup)
	{
		g := apiGroup.Group("", requireParent)
		dashboardHandler.RegisterRoutes(g)
	}
	{
		g := apiGroup.Group("", requireAny)
		messageHandler.RegisterRoutes(g)
	}
	// Kid-side home aggregate uses JWT auth (kid_id from token claims, reusing the parent-side Build).
	apiGroup.GET("/kid/dashboard", dashboardHandler.KidOverview, requireKid)
	inviteHandler.RegisterRoutes(apiGroup)
	{
		g := apiGroup.Group("", requireAny)
		kpHandler.RegisterRoutes(g)
	}
	{
		g := apiGroup.Group("", requireParent)
		taskHandler.RegisterRoutes(g)
	}
	{
		g := apiGroup.Group("", onbBypass)
		userHandler.RegisterRoutes(g)
	}
	authHandler.RegisterRoutes(apiGroup)
	{
		g := apiGroup.Group("", requireParent)
		imageSettingsHandler.RegisterRoutes(g)
	}
	onboardingHandler.RegisterRoutes(apiGroup)

	// Unmatched /api/* returns JSON 404 (instead of falling through to the SPA fallback
	// returning 200 HTML).
	// Must be registered after the apiGroup routes and before the SPA /* route.
	apiGroup.Any("/*", func(c *echo.Context) error {
		return c.JSON(http.StatusNotFound, map[string]any{
			"code":    40004,
			"message": "endpoint not found",
			"detail":  c.Request().Method + " " + c.Request().URL.Path,
		})
	})

	// Frontend static assets + SPA fallback (must be registered last: /* must not swallow the
	// /api/* and /health routes above). The frontend build output is embedded into the single
	// binary via go:embed; when not built, a warning is printed and it is skipped.
	if spa, err := web.Handler(); err != nil {
		logger.Warn("frontend assets unavailable; SPA routes disabled", "error", err)
	} else {
		e.GET("/*", echo.WrapHandler(spa))
	}

	// Startup + graceful shutdown: Echo v5's StartConfig has built-in signal-driven graceful shutdown
	// (GracefulTimeout defaults to 10s, consistent with the previous implementation).
	runCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Resident background execution: exits when runCtx is cancelled (Ctrl-C / SIGTERM); a task
	// currently executing is not interrupted.
	var jobs sync.WaitGroup

	logger.Info("server started",
		"addr", addr,
		"version", version,
		"build_time", buildTime,
	)

	err = (echo.StartConfig{
		Address:         addr,
		HideBanner:      true,
		HidePort:        true,
		GracefulTimeout: 10 * time.Second,
		BeforeServeFunc: func(*http.Server) error {
			if err := taskRepo.RecoverInterrupted(runCtx); err != nil {
				return fmt.Errorf("recover interrupted tasks: %w", err)
			}
			if err := cleanStaleTemp(runCtx, taskRepo, dataDir); err != nil {
				logger.Warn("staging cleanup incomplete", "error", err)
			}
			jobs.Go(func() { maintenanceScheduler.Run(runCtx) })
			jobs.Go(func() { worker.Run(runCtx, taskWorker) })
			return nil
		},
	}).Start(runCtx, e)
	stop()
	jobs.Wait()
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("server error", "error", err)
		os.Exit(1)
	}
	logger.Info("server stopped")
}

// subjectDictionary is the subset of domain.SubjectRepository needed to seed and
// verify the subject dictionary at startup.
type subjectDictionary interface {
	ImportSeed(ctx context.Context, rows []*domain.Subject) (int64, error)
	List(ctx context.Context) ([]*domain.Subject, error)
}

// ensureSubjectDictionary copies the embedded seed on first start, imports the
// subjects idempotently, and fails with an actionable error when the database
// still has no subjects (which would make kid registration impossible).
func ensureSubjectDictionary(ctx context.Context, dataDir string, repo subjectDictionary, logger *slog.Logger) error {
	var initErr error
	if seedRes, err := seed.EnsureSeed(dataDir); err != nil {
		initErr = fmt.Errorf("ensure builtin seed: %w", err)
		logger.Warn("ensure builtin seed failed", "error", err)
	} else if len(seedRes.Copied) > 0 {
		logger.Info("builtin seed bootstrapped", "copied", seedRes.Copied)
	}
	if rows, err := seed.LoadSubjects(ctx, dataDir); err != nil {
		initErr = fmt.Errorf("load subjects seed: %w", err)
		logger.Warn("load subjects seed failed", "error", err)
	} else if n, err := repo.ImportSeed(ctx, rows); err != nil {
		initErr = fmt.Errorf("import subjects seed: %w", err)
		logger.Warn("import subjects seed failed", "error", err)
	} else if n > 0 {
		logger.Info("subjects seed inserted", "inserted", n)
	}
	subjects, err := repo.List(ctx)
	if err != nil {
		return fmt.Errorf("check subject dictionary: %w", err)
	}
	if len(subjects) == 0 {
		seedFile := filepath.Join(dataDir, "seed", "subjects.json")
		if initErr != nil {
			return fmt.Errorf("no usable subject dictionary: %w; fix or delete %s and restart", initErr, seedFile)
		}
		return fmt.Errorf("no usable subject dictionary: %s is empty; restore or delete it and restart", seedFile)
	}
	return nil
}

func newLogger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{AddSource: true}))
}
