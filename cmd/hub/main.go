package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/joho/godotenv"
	"golang.org/x/term"

	"github.com/asdl/hub/internal/advice"
	"github.com/asdl/hub/internal/api/handlers"
	"github.com/asdl/hub/internal/api/middleware"
	"github.com/asdl/hub/internal/auth"
	"github.com/asdl/hub/internal/cli"
	"github.com/asdl/hub/internal/db"
	"github.com/asdl/hub/internal/embeddedpg"
	"github.com/asdl/hub/internal/hubbackup"
	"github.com/asdl/hub/internal/hubplugins"
	"github.com/asdl/hub/internal/mcp"
	"github.com/asdl/hub/internal/models"
	"github.com/asdl/hub/internal/nginx"
	"github.com/asdl/hub/internal/nodes"
	"github.com/asdl/hub/internal/notify"
	"github.com/asdl/hub/internal/orchestrator"
	"github.com/asdl/hub/internal/pluginsdk"
	"github.com/asdl/hub/internal/status"
	"github.com/asdl/hub/internal/terminal"
	"github.com/asdl/hub/internal/update"
)

type Config struct {
	Server struct {
		Port        int      `yaml:"port"`
		VPNNetworks []string `yaml:"vpn_networks"`
		// Peers whose X-Forwarded-For / X-Real-IP the Hub believes: the nginx
		// in front of it. Anyone else's headers are ignored.
		TrustedProxies []string `yaml:"trusted_proxies"`
		HubURL         string
	} `yaml:"server"`
	Database struct {
		Host     string `yaml:"host"`
		Port     int    `yaml:"port"`
		User     string `yaml:"user"`
		Password string `yaml:"password"`
		Name     string `yaml:"name"`
		SSLMode  string `yaml:"sslmode"`
	} `yaml:"database"`
}

// Version is set at build time (-ldflags "-X main.Version=v1.2.3").
var Version = "dev"

func main() {
	// asdl-hub <command> is the command line; no arguments (as the service
	// runs it) or "serve" starts the server.
	if cli.IsCommand(os.Args[1:]) {
		os.Exit(cli.Run(os.Args[1:], Version))
	}

	// Load .env file
	if err := godotenv.Load(); err != nil {
		// Someone typed "asdl-hub serve" in a terminal outside the Hub's
		// folder: explain instead of trying the default database password.
		if os.Getenv("DB_PASSWORD") == "" && term.IsTerminal(int(os.Stdin.Fd())) {
			fmt.Fprint(os.Stderr, `asdl-hub serve runs the Hub server, and reads its settings from .env in the
current folder. There is none here.

The installed Hub already runs as a service (settings in /opt/asdl-hub/.env):
  systemctl status asdl-hub        is it running?
  sudo asdl-hub status             what it's doing
  journalctl -u asdl-hub -f        its log

To run it by hand instead, stop the service first:
  sudo systemctl stop asdl-hub
  cd /opt/asdl-hub && sudo -u asdl-hub ./bin/asdl-hub serve

For the command line, run: asdl-hub help
`)
			os.Exit(1)
		}
		log.Println("⚠️  No .env file found, using environment variables")
	}

	cfg := loadConfig()

	// DB_EMBEDDED=true: the Hub runs its own PostgreSQL as a child process, so one service covers both
	var pgServer *embeddedpg.Server
	if embeddedpg.Enabled() {
		workDir, _ := os.Getwd()
		pgCfg := embeddedpg.ConfigFromEnv(workDir)
		var err error
		if pgServer, err = embeddedpg.Start(pgCfg); err != nil {
			log.Fatalf("Failed to start the embedded database: %v", err)
		}
		cfg.Database.Host = "127.0.0.1"
		cfg.Database.Port = int(pgCfg.Port)
		cfg.Database.User = pgCfg.User
		cfg.Database.Password = pgCfg.Password
		cfg.Database.Name = pgCfg.Database
		cfg.Database.SSLMode = "disable"

		// "serve --db-only" runs just the database (to restore a backup into it before the Hub starts)
		if len(os.Args) > 2 && os.Args[2] == "--db-only" {
			log.Println("Embedded database is up (database only). Stop it with Ctrl-C or SIGTERM.")
			stop := make(chan os.Signal, 1)
			signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
			<-stop
			if err := pgServer.Stop(); err != nil {
				log.Printf("Stopping the embedded database: %v", err)
			}
			return
		}
	}

	if cfg.Database.Password == "dbpass123" {
		log.Println("⚠️  DB_PASSWORD is not set — using the insecure default. Set DB_PASSWORD before deploying anywhere but local dev.")
	}

	// Build PostgreSQL DSN
	dsn := fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=%s sslmode=%s",
		cfg.Database.Host,
		cfg.Database.Port,
		cfg.Database.User,
		cfg.Database.Password,
		cfg.Database.Name,
		cfg.Database.SSLMode,
	)

	database, err := db.Init(dsn)
	if err != nil {
		log.Fatalf("Failed to initialize database: %v", err)
	}

	// auth initialization
	jwtSecret := os.Getenv("JWT_SECRET")

	// Project secrets are encrypted with SECRETS_KEY, or with a key derived
	// from JWT_SECRET when it isn't set. Set SECRETS_KEY before rotating
	// JWT_SECRET, or stored secrets become unreadable.
	secretsKey := getEnv("SECRETS_KEY", jwtSecret)
	if err := models.SetSecretsKey(secretsKey); err != nil {
		log.Fatalf("Set JWT_SECRET or SECRETS_KEY: %v", err)
	}
	models.EncryptLegacySecrets(database)
	authService := auth.NewAuthService(database, jwtSecret)
	// sudo asdl-hub <command> on this server uses this token.
	authService.StartCLIToken(cli.LocalTokenFile)
	authHandlers := handlers.NewAuthHandlers(authService)

	// github handler
	deployer := orchestrator.NewDeployer(database)
	deployHandler := handlers.NewDeployHandler(database, cfg.Server.HubURL, deployer)

	// Node service — manages node registration, heartbeats, and offline detection
	nodeService := nodes.NewNodeService(database)
	adviceService := advice.NewAdviceService(database)
	nodeService.StartOfflineSweeper()
	adviceService.StartWatcher()
	nodeService.StartHeartbeatTrimmer()
	nodeOps := orchestrator.NewNodeOpsService(database, deployer)

	// Nginx service — generates and reloads nginx config from running projects
	nginxService := nginx.NewNginxService(database)

	// Job service — handles job queue (claim/complete lifecycle for agents)
	jobService := orchestrator.NewJobService(database)
	jobService.StartStuckJobSweeper()

	// Container service — manages raw container operations
	containerService := orchestrator.NewContainerService(database)

	// Project service — tracks running projects and their health state
	projectService := orchestrator.NewProjectService(database, deployer)
	projectService.RepairInvalidPorts()
	pluginService := orchestrator.NewPluginService(database, projectService.RedeployProject)

	// Plugin snapshots: copies of a plugin's data kept on the Hub, so it survives a node failing or a move.
	// Nodes reach the Hub over the mesh (the routes are mesh-only), so the address is the Hub's mesh IP.
	snapshotURL := os.Getenv("SNAPSHOT_URL")
	if snapshotURL == "" && os.Getenv("WG_HUB_IP") != "" {
		snapshotURL = fmt.Sprintf("http://%s:%d", os.Getenv("WG_HUB_IP"), cfg.Server.Port)
	}
	nodeURL := strings.TrimRight(snapshotURL, "/")
	if strings.EqualFold(os.Getenv("SNAPSHOTS"), "off") {
		snapshotURL = ""
	}
	orchestrator.SetSnapshotHub(secretsKey, snapshotURL, int64(getEnvAsInt("SNAPSHOT_MAX_MB", 32))<<20, getEnvAsInt("SNAPSHOT_KEEP", 3))
	snapshotService := orchestrator.NewSnapshotService(database, projectService.RedeployProject)
	if snapshotURL != "" {
		snapshotService.StartScheduler()
	} else {
		log.Println("📸 Plugin snapshots are off (set WG_HUB_IP or SNAPSHOT_URL to turn them on)")
	}

	hubBackups := hubbackup.New(database, hubbackup.Config{DSN: dsn, Dir: getEnv("BACKUP_DIR", "./data/hub-backups"), EnvFile: ".env",
		Version: Version, NodeURL: nodeURL, Secret: secretsKey})

	// Regenerate nginx when a deploy or project edit changes where a domain points
	updateRoutes := func() {
		if err := nginxService.UpdateNginxConfig(); err != nil {
			log.Printf("⚠️ Failed to update Nginx config: %v", err)
		}
	}
	jobService.SetRoutesChangedHook(updateRoutes)
	projectService.SetRoutesChangedHook(updateRoutes)
	pluginService.SetRoutesChangedHook(updateRoutes)

	// Migration service — handles container migrations between nodes
	migrationService := orchestrator.NewMigrationService(database, jobService, nginxService, deployer)
	migrationService.StartMigrationSweeper()

	// Health service — periodic health checks with auto-failover on unhealthy projects
	healthService := orchestrator.NewHealthService(database, migrationService, nginxService, deployer)
	healthService.StartHealthChecker()

	// Notifications — sends events (deploys, failovers, nodes going down)
	// to Discord, Slack, Telegram, ntfy, email or webhooks
	notificationService := notify.NewNotificationService(database, cfg.Server.HubURL)

	updateService := update.NewUpdateService(Version)
	updateService.SetInFlightJobs(func() int { return orchestrator.JobsInFlight(database) })
	updateService.Start()
	log.Printf("ASDL Hub %s", Version)

	// Routes live in files nginx reads, so bring them in line with the
	// database at startup (e.g. after an upgrade or a manual nginx change).
	go updateRoutes()

	// Settings service and handler
	settingsService := auth.NewSettingsService(database, authService, jwtSecret)
	settingsService.HashStoredTokens()
	settingsHandlers := handlers.NewSettingsHandlers(settingsService)
	placementHandlers := orchestrator.NewPlacementHandlers(database, migrationService)
	statusService := status.NewStatusService(database)
	authHandlers.CLI = auth.NewCLIAuth(authService, settingsService)

	// enrollment and wireguard services
	wireGuardService := nodes.NewWireGuardService(database)
	enrollmentService := nodes.NewEnrollmentService(database, wireGuardService, jwtSecret, cfg.Server.Port)
	enrollmentHandlers := handlers.NewEnrollmentHandlers(enrollmentService, wireGuardService)

	// terminal service and handlers
	terminalService := terminal.NewTerminalService(database, enrollmentService)
	terminalHandlers := handlers.NewTerminalHandlers(terminalService, authService)
	// Start the migration enforcer goroutine
	go func() {
		ticker := time.NewTicker(60 * time.Second)
		for range ticker.C {
			masterID := settingsService.GetMasterNodeID()
			if masterID != "" {
				migrationService.EnforceMasterNode(masterID)
			}
		}
	}()

	// PRODUCTION_MODE (on unless set to false) runs Gin in release mode; an
	// explicit GIN_MODE still wins.
	if os.Getenv("GIN_MODE") == "" {
		if db.ProductionMode() {
			gin.SetMode(gin.ReleaseMode)
		} else {
			gin.SetMode(gin.DebugMode)
		}
	}
	router := gin.New()
	// Without this Gin believes X-Forwarded-For from anyone, so the mesh-only
	// routes and node identity (both read the client address) could be faked
	// from the internet.
	if err := middleware.TrustOnlyProxies(router, cfg.Server.TrustedProxies); err != nil {
		log.Fatalf("invalid TRUSTED_PROXIES %v: %v", cfg.Server.TrustedProxies, err)
	}
	// Nodes poll these every few seconds; logging them would bury
	// everything else.
	router.Use(gin.LoggerWithConfig(gin.LoggerConfig{
		SkipPaths: []string{"/api/v1/jobs/claim", "/api/v1/nodes/self/heartbeat", "/api/v1/auth/cli/poll", "/health"},
	}), gin.Recovery())

	// CORS middleware — reflect only allow-listed origins. "*" combined with
	// credentials is rejected by browsers anyway and defeats the point of CORS.
	allowedOrigins := getEnvAsStringSlice("CORS_ALLOWED_ORIGINS", []string{"http://localhost:3000"})
	auth.SetAllowedOrigins(allowedOrigins)
	router.Use(func(c *gin.Context) {
		origin := c.GetHeader("Origin")
		for _, allowed := range allowedOrigins {
			if origin == allowed {
				c.Header("Access-Control-Allow-Origin", origin)
				c.Header("Access-Control-Allow-Credentials", "true")
				c.Header("Vary", "Origin")
				break
			}
		}
		c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		c.Header("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Requested-With, X-Hub-Client")

		if c.Request.Method == "OPTIONS" {
			c.AbortWithStatus(204)
			return
		}

		c.Next()
	})

	// Health check
	router.GET("/health", func(c *gin.Context) {
		// The dashboard has a Health page at the same address: browsers
		// opening it get the page, scripts and agents the JSON.
		if strings.Contains(c.GetHeader("Accept"), "text/html") {
			for _, f := range []string{"./dashboard/out/health/index.html", "./dashboard/out/health.html"} {
				if _, err := os.Stat(f); err == nil {
					c.File(f)
					return
				}
			}
		}
		c.JSON(http.StatusOK, gin.H{
			"status": "healthy",
			"time":   time.Now().Format(time.RFC3339),
		})
	})

	// Auth routes (public - no auth required)
	auth := router.Group("/api/v1/auth")
	{
		auth.POST("/login", authHandlers.Login)
		auth.POST("/2fa/login", authHandlers.LoginTwoFactor)
		auth.POST("/passkey/login/begin", authHandlers.PasskeyLoginBegin)
		auth.POST("/passkey/login/finish", authHandlers.PasskeyLoginFinish)
		auth.POST("/cli/start", authHandlers.CLIStart)
		auth.POST("/cli/poll", authHandlers.CLIPoll)
	}

	// PUBLIC API ROUTES - No authentication required
	public := router.Group("/api/v1")
	{
		// Public — agent calls this during enrollment
		public.POST("/enrollment/enroll", enrollmentHandlers.Enroll)
		public.DELETE("/enrollment/rollback/:node_id", enrollmentHandlers.Rollback)
		public.POST("/deploy", deployHandler.Deploy)

		// Install script
		router.GET("/install", func(c *gin.Context) {
			// 1. Read the raw file from disk
			scriptBytes, err := os.ReadFile("./static/agent_install_script.sh")
			if err != nil {
				log.Printf("Failed to read install script: %v", err)
				c.String(http.StatusInternalServerError, "Install script not found")
				return
			}

			// 2. Get the Hub URL from env
			hubURL := os.Getenv("PUBLIC_URL")
			if hubURL == "" {
				hubPort := os.Getenv("SERVER_PORT")
				if hubPort == "" {
					hubPort = "8080"
				}
				hubURL = fmt.Sprintf("http://localhost:%s", hubPort)
			}

			// 3. Inject the URL into the HUB_URL placeholder only; the script
			// uses %s elsewhere (printf, stat -f '%Su') which must stay intact
			script := strings.Replace(string(scriptBytes), `HUB_URL="%s"`, `HUB_URL="`+hubURL+`"`, 1)

			// 4. Serve the final script
			c.Header("Content-Type", "text/plain")
			c.String(http.StatusOK, script)
		})

		// Mesh-only routes — node identity here is derived purely from
		// source IP, so these must never be reachable from outside the
		// WireGuard network.
		mesh := public.Group("/")
		mesh.Use(middleware.VPNOnly(cfg.Server.VPNNetworks))
		{
			mesh.POST("/nodes", nodeService.Register)
			mesh.POST("/nodes/:id/heartbeat", nodeService.Heartbeat)
			mesh.POST("/nodes/:id/going-away", nodeService.GoingAway)
			mesh.POST("/nodes/:id/maintenance", nodeOps.SetMaintenanceFromNode)
			mesh.POST("/jobs/claim", jobService.Claim)
			mesh.POST("/jobs/:id/logs", jobService.AppendLogs)
			mesh.POST("/jobs/:id/complete", jobService.Complete)
			// Plugin snapshots: each also needs the project's own token, so one node can't read another app's data.
			mesh.POST("/snapshots/:project/:plugin", snapshotService.Upload)
			mesh.GET("/snapshots/:project/:plugin/meta", snapshotService.Meta)
			mesh.GET("/snapshots/:project/:plugin/latest", snapshotService.Latest)
			mesh.GET("/hub-backup-files/:name", hubBackups.ForNode)
			mesh.GET("/moves/:move/resume-ok", orchestrator.NewMoveService(database).ResumeOK)
		}

		public.GET("/status/apps", statusService.Public)
		public.GET("/status", func(c *gin.Context) {
			var nodes []models.Node
			database.Order("online DESC, vpn_ip ASC").Find(&nodes)

			type NodeStatus struct {
				Hostname    string  `json:"hostname"`
				Online      bool    `json:"online"`
				PingLatency float64 `json:"ping_latency"`
			}

			result := make([]NodeStatus, len(nodes))
			for i, n := range nodes {
				result[i] = NodeStatus{
					Hostname:    n.Hostname,
					Online:      n.Online,
					PingLatency: n.PingLatency,
				}
			}

			onlineCount := 0
			for _, n := range nodes {
				if n.Online {
					onlineCount++
				}
			}

			c.JSON(http.StatusOK, gin.H{
				"nodes":  result,
				"online": onlineCount,
				"total":  len(nodes),
			})
		})
	}

	// MCP endpoint for AI assistants. Its own bearer token (scoped, made with `asdl-hub mcp token create`) decides which
	// tools work; the tools call this same router as an in-process viewer or operator, never as an admin.
	mcpTokens := mcp.NewTokenStore(database)
	mcpServer := mcp.New(mcpTokens, func(role, user, method, path string, body any) (int, []byte) {
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, "/api/v1"+path, rd)
		if err != nil {
			return http.StatusBadRequest, []byte(`{"error":"bad request"}`)
		}
		req.RemoteAddr = "127.0.0.1:0"
		req.Header.Set("Content-Type", "application/json")
		middleware.MarkInternal(req, role, user)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec.Code, rec.Body.Bytes()
	})
	router.Any("/mcp", mcpServer.Handle)

	// Plugins of the Hub itself: none come with it; admins install them from the catalog. They use the MCP tools too,
	// with the scopes shown at install.
	hubPlugins := hubplugins.New(database, getEnv("PLUGIN_DIR", "./data/hub-plugins"), cfg.Server.HubURL, os.Getenv("PLUGIN_CATALOG_URL"),
		func(who string, scopes []string, tool string, args map[string]any) (any, error) {
			caller := &mcp.Caller{Name: who, Scopes: map[string]bool{}}
			for _, s := range scopes {
				caller.Scopes[s] = true
			}
			return mcpServer.Call(caller, tool, args)
		})
	// Moves and failover save and restore data through snapshots, so their code stays in the Hub.
	hubPlugins.AddBuiltin(hubplugins.Builtin{
		Manifest: pluginsdk.Manifest{ID: "snapshots", Name: "Snapshots", Version: "1.0.0", API: pluginsdk.API,
			Description: "Copies of an app plugin's data (like Redis) kept on the Hub, put back when a node fails or the app moves."},
		Page:       "/snapshots",
		RemoveNote: "Copies that are already stored are kept.",
		Unavailable: func() string {
			if orchestrator.SnapshotsConfigured() {
				return ""
			}
			return "Nodes can't send snapshots to this Hub yet: set WG_HUB_IP or SNAPSHOT_URL and restart it."
		},
		UsedBy: func() ([]string, error) { return orchestrator.SnapshotUsers(database) },
		Set:    orchestrator.SwitchSnapshots,
	})
	// Restoring runs without a working Hub, so the format has to be part of the Hub's own program.
	hubPlugins.AddBuiltin(hubplugins.Builtin{
		Manifest: pluginsdk.Manifest{ID: "hub-backup", Name: "Hub backup", Version: "1.0.0", API: pluginsdk.API,
			Description: "An encrypted copy of the whole Hub on your own nodes every night, so you can bring it back on a new server."},
		Page:       "/backups",
		RemoveNote: "No new backups are made. The ones on your nodes stay there, and your recovery key still opens them.",
		Unavailable: func() string {
			if nodeURL != "" {
				return ""
			}
			return "Nodes can't download from this Hub yet: set WG_HUB_IP or SNAPSHOT_URL and restart it."
		},
		UsedBy: func() ([]string, error) { return nil, nil },
		Status: hubBackups.Info,
		Set:    hubBackups.Switch,
	})
	hubBackups.Start()
	notify.PluginTypes = hubPlugins.Channels
	go hubPlugins.StartAll()
	router.Any(hubplugins.PublicPath, hubPlugins.Public)

	// PROTECTED API ROUTES - Require JWT authentication with role-based access control
	protected := router.Group("/api/v1")
	protected.Use(middleware.Auth(authService))
	{
		// Admin only. A terminal is a shell on the node, so operators and viewers
		// don't get one. The handler checks the role too, so a mistake here
		// can't open it up.
		protected.GET("/nodes/:id/terminal", middleware.RequireRole(models.RoleAdmin), terminalHandlers.Terminal)

		// All authenticated roles
		protected.GET("/auth/me", authHandlers.Me)
		// MCP access tokens for AI assistants: made, listed and revoked by admins only.
		protected.GET("/mcp/tokens", middleware.RequireRole(models.RoleAdmin), mcpTokens.HandleList)
		protected.POST("/mcp/tokens", middleware.RequireRole(models.RoleAdmin), mcpTokens.HandleCreate)
		protected.DELETE("/mcp/tokens/:id", middleware.RequireRole(models.RoleAdmin), mcpTokens.HandleRevoke)
		protected.GET("/auth/cli/request", authHandlers.CLIRequest)
		protected.POST("/auth/cli/approve", authHandlers.CLIApprove)
		protected.POST("/auth/cli/deny", authHandlers.CLIDeny)
		protected.POST("/auth/2fa/setup", authHandlers.SetupTwoFactor)
		protected.POST("/auth/2fa/enable", authHandlers.EnableTwoFactor)
		protected.POST("/auth/2fa/disable", authHandlers.DisableTwoFactor)
		protected.POST("/auth/logout", authHandlers.Logout)
		protected.GET("/auth/sessions", authHandlers.ListSessions)
		protected.DELETE("/auth/sessions/:id", authHandlers.RevokeSession)
		protected.POST("/auth/sessions/revoke-others", authHandlers.RevokeOtherSessions)
		protected.GET("/auth/passkeys", authHandlers.ListPasskeys)
		protected.POST("/auth/passkeys/register/begin", authHandlers.PasskeyRegisterBegin)
		protected.POST("/auth/passkeys/register/finish", authHandlers.PasskeyRegisterFinish)
		protected.DELETE("/auth/passkeys/:id", authHandlers.DeletePasskey)
		protected.GET("/stats", func(c *gin.Context) {
			var nodes []models.Node
			var projects []models.Project

			database.Find(&nodes)
			onlineNodes := 0
			for _, n := range nodes {
				if n.Online {
					onlineNodes++
				}
			}

			// Totals cover today only: since the viewer's midnight when the
			// dashboard sends it (?since=RFC3339), else the server's.
			// Running and pending are live states, so they count every job.
			y, m, d := time.Now().Date()
			since := time.Date(y, m, d, 0, 0, 0, 0, time.Local)
			if t, err := time.Parse(time.RFC3339, c.Query("since")); err == nil {
				since = t
			}
			countJobs := func(q string, args ...interface{}) int {
				var n int64
				database.Model(&models.Job{}).Where(q, args...).Count(&n)
				return int(n)
			}
			jobsToday := countJobs("created_at >= ?", since)
			success := countJobs("created_at >= ? AND status = ?", since, models.JobStatusCompleted)
			failed := countJobs("created_at >= ? AND status = ?", since, models.JobStatusFailed)
			pending := countJobs("status = ?", models.JobStatusPending)
			running := countJobs("status = ?", models.JobStatusRunning)

			database.Find(&projects)
			healthyProjects, unhealthyProjects := 0, 0
			for _, p := range projects {
				if p.HealthStatus == "healthy" {
					healthyProjects++
				} else if p.HealthStatus == "unhealthy" {
					unhealthyProjects++
				}
			}

			c.JSON(http.StatusOK, gin.H{
				"nodes":             len(nodes),
				"onlineNodes":       onlineNodes,
				"jobs":              jobsToday,
				"success":           success,
				"failed":            failed,
				"pending":           pending,
				"running":           running,
				"projects":          len(projects),
				"healthyProjects":   healthyProjects,
				"unhealthyProjects": unhealthyProjects,
			})

		})

		// Viewer+ (all authenticated roles)
		viewer := protected.Group("/")
		viewer.Use(middleware.RequireRole(models.RoleAdmin, models.RoleOperator, models.RoleViewer))
		{
			viewer.GET("/nodes", nodeService.List)
			viewer.GET("/nodes/uptime", nodeService.Uptime)
			viewer.GET("/advice", adviceService.List)
			viewer.GET("/system", adviceService.Hub)
			viewer.GET("/nodes/:id/details", nodeService.GetNodeDetails)
			viewer.GET("/nodes/:id/samples", nodeService.Samples)
			viewer.GET("/nodes/:id", nodeService.Get)
			viewer.GET("/nodes/:id/connection", nodeOps.Connection)
			viewer.GET("/plugins", pluginService.List)

			viewer.GET("/jobs", jobService.List)
			viewer.GET("/jobs/:id", jobService.Get)
			viewer.GET("/jobs/:id/logs", jobService.GetLogs)
			viewer.GET("/jobs/:id/stream", jobService.Stream)

			viewer.GET("/containers", containerService.ListContainers)
			viewer.GET("/containers/:id", containerService.GetContainer)

			viewer.GET("/projects", projectService.ListProjects)
			viewer.GET("/projects/:id", projectService.GetProject)
			viewer.GET("/nodes/:id/projects", projectService.GetProjectsByNode)
			viewer.GET("/projects/:id/health", healthService.GetProjectHealth)
			viewer.GET("/projects/:id/placement", healthService.GetPlacement)
			viewer.GET("/projects/:id/rollback", projectService.RollbackInfo)
			viewer.GET("/status/apps/internal", statusService.Internal)

			viewer.GET("/migrations", migrationService.ListMigrations)
			viewer.GET("/migrations/:id", migrationService.GetMigration)
		}

		// Operator+ (operator and admin)
		operator := protected.Group("/")
		operator.Use(middleware.RequireRole(models.RoleAdmin, models.RoleOperator))
		{
			operator.POST("/agents/deploy", func(c *gin.Context) {
				var nodes []models.Node
				database.Where("online = ?", true).Find(&nodes)

				if len(nodes) == 0 {
					c.JSON(http.StatusOK, gin.H{"message": "no online nodes", "dispatched": 0})
					return
				}

				dispatched := 0
				for _, node := range nodes {
					job := &models.Job{
						ID:     uuid.New().String(),
						NodeID: node.ID,
						Type:   "agent_update",
						Status: models.JobStatusPending,
						Command: `set -e

OS=$(uname -s | tr '[:upper:]' '[:lower:]')
if [ "$OS" = "darwin" ]; then
    BINARY="asdl-agent-mac"
    # Install coreutils if sha256sum is missing
    if ! command -v sha256sum &>/dev/null; then
        echo "📦 Installing coreutils for sha256sum..."
        if command -v brew &>/dev/null; then
            brew install coreutils
            # Add coreutils to PATH for this session
            export PATH="/usr/local/opt/coreutils/libexec/gnubin:$PATH"
            CHECKSUM_CMD="sha256sum"
        else
            echo "⚠️  Homebrew not found, installing from source may take time..."
            # Fallback to using shasum (built-in on macOS)
            CHECKSUM_CMD="shasum -a 256"
        fi
    else
        CHECKSUM_CMD="sha256sum"
    fi
else
    BINARY="asdl-agent-linux"
    if [ "$(uname -m)" = "aarch64" ] || [ "$(uname -m)" = "arm64" ]; then BINARY="asdl-agent-arm64-linux"; fi
    # Install coreutils if sha256sum is missing (Linux)
    if ! command -v sha256sum &>/dev/null; then
        echo "Installing coreutils for sha256sum..."
        if command -v apt-get &>/dev/null; then
            apt-get update -qq && apt-get install -y -qq coreutils
        elif command -v yum &>/dev/null; then
            yum install -y -q coreutils
        elif command -v apk &>/dev/null; then
            apk add --no-cache coreutils
        else
            echo "No package manager found, checksum verification will be skipped"
            CHECKSUM_CMD=""
        fi
    else
        CHECKSUM_CMD="sha256sum"
    fi
fi

echo "Downloading agent binary..."
curl -fsSL https://github.com/asadullahbro/asdl-agent/releases/latest/download/$BINARY -o /tmp/asdl-agent-new

# Skip checksum if no tool available
if [ -z "$CHECKSUM_CMD" ] || ! command -v $(echo $CHECKSUM_CMD | awk '{print $1}') &>/dev/null; then
    echo "No checksum tool available, skipping verification"
    echo "Binary downloaded without checksum verification"
    chmod +x /tmp/asdl-agent-new
    if [ "$OS" = "darwin" ]; then
        sudo mv /tmp/asdl-agent-new /usr/local/bin/asdl-agent
        launchctl bootout gui/$(id -u) ~/Library/LaunchAgents/com.asdl.agent.plist 2>/dev/null || true
        launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.asdl.agent.plist
    else
        sudo mv /tmp/asdl-agent-new /usr/local/bin/asdl-agent
        (sleep 3 && sudo systemctl restart asdl-agent) &
    fi
    echo "Agent updated successfully"
    exit 0
fi

echo "Verifying checksum..."
EXPECTED=$(curl -fsSL https://github.com/asadullahbro/asdl-agent/releases/latest/download/checksums.txt | grep "$BINARY" | awk '{print $1}')
ACTUAL=$($CHECKSUM_CMD /tmp/asdl-agent-new | awk '{print $1}')

if [ "$EXPECTED" != "$ACTUAL" ]; then
    echo "Checksum mismatch! Expected: $EXPECTED, Got: $ACTUAL"
    rm /tmp/asdl-agent-new
    exit 1
fi

echo "Checksum verified"
chmod +x /tmp/asdl-agent-new

if [ "$OS" = "darwin" ]; then
    sudo mv /tmp/asdl-agent-new /usr/local/bin/asdl-agent
    launchctl bootout gui/$(id -u) ~/Library/LaunchAgents/com.asdl.agent.plist 2>/dev/null || true
    launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.asdl.agent.plist
else
    sudo mv /tmp/asdl-agent-new /usr/local/bin/asdl-agent
    (sleep 3 && sudo systemctl restart asdl-agent) &
fi

echo "Agent updated successfully"
`,
						MaxRetries: 1,
						CreatedAt:  time.Now(),
					}
					if err := database.Create(job).Error; err != nil {
						log.Printf("Failed to create agent_update job for node %s: %v", node.Hostname, err)
						continue
					}
					dispatched++
					log.Printf("📦 Agent update job dispatched to %s", node.Hostname)
				}

				c.JSON(http.StatusOK, gin.H{
					"message":    fmt.Sprintf("Agent update dispatched to %d nodes", dispatched),
					"dispatched": dispatched,
					"total":      len(nodes),
				})
			})

			operator.POST("/jobs", jobService.Create)

			operator.POST("/nginx/update", func(c *gin.Context) {
				if err := nginxService.UpdateNginxConfig(); err != nil {
					c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
					return
				}
				c.JSON(http.StatusOK, gin.H{"message": "nginx config updated"})
			})

			operator.POST("/containers/:id/stop", containerService.StopContainer)
			operator.POST("/containers/:id/start", containerService.StartContainer)
			operator.POST("/containers/:id/restart", containerService.RestartContainer)
			operator.PUT("/nodes/:id/maintenance", nodeOps.SetMaintenanceHandler)
			operator.PUT("/nodes/:id/parallel-jobs", nodeOps.SetParallelJobs)
			// Logs can contain secrets, so reading them needs operator too.
			operator.POST("/nodes/:id/containers/:name/logs", nodeOps.ContainerLogs)
			operator.POST("/nodes/:id/containers/:name/restart", nodeOps.RestartContainer)

			operator.POST("/projects", projectService.CreateProject)
			operator.PUT("/projects/:id", projectService.UpdateProject)
			operator.DELETE("/projects/:id", projectService.DeleteProject)
			operator.POST("/projects/:id/redeploy", projectService.Redeploy)
			operator.POST("/projects/:id/rollback", projectService.Rollback)

			operator.POST("/migrations", migrationService.MigrateProject)

			// Operator+ — github actions
			operator.GET("/deploy/allowed", deployHandler.ListAllowed)
			operator.POST("/deploy/allowed", deployHandler.AddAllowed)
			operator.DELETE("/deploy/allowed/:id", deployHandler.RemoveAllowed)
			operator.GET("/deploy/tokens", deployHandler.ListGitHubTokens)
			operator.POST("/deploy/tokens", deployHandler.AddGitHubToken)
			operator.DELETE("/deploy/tokens/:id", deployHandler.RemoveGitHubToken)
			operator.GET("/deploy/history", deployHandler.ListDeployments)
		}

		// Admin only - forget a node (its apps must have moved off it)
		protected.DELETE("/nodes/:id", middleware.RequireRole(models.RoleAdmin), func(c *gin.Context) {
			nodeService.Remove(c, wireGuardService.RemoveNodePeers)
		})

		// Admin only - Enrollment token management
		adminEnrollment := protected.Group("/enrollment")
		adminEnrollment.Use(middleware.RequireRole(models.RoleAdmin))
		{
			adminEnrollment.POST("/tokens", enrollmentHandlers.CreateToken)
			adminEnrollment.GET("/tokens", enrollmentHandlers.ListTokens)
			adminEnrollment.DELETE("/tokens/:id", enrollmentHandlers.RevokeToken)
			adminEnrollment.GET("/wireguard/status", enrollmentHandlers.WireGuardStatus)
		}

		// Admin only - Settings
		settings := protected.Group("/settings")
		settings.Use(middleware.RequireRole(models.RoleAdmin))
		protected.POST("/plugins/custom", middleware.RequireRole(models.RoleAdmin), pluginService.AddCustom)
		protected.DELETE("/plugins/custom/:id", middleware.RequireRole(models.RoleAdmin), pluginService.RemoveCustom)
		protected.GET("/projects/:id/plugins", pluginService.ProjectPlugins)
		protected.POST("/projects/:id/plugins", middleware.RequireRole(models.RoleAdmin, models.RoleOperator), pluginService.Attach)
		protected.DELETE("/projects/:id/plugins/:plugin", middleware.RequireRole(models.RoleAdmin, models.RoleOperator), pluginService.Detach)
		protected.PUT("/projects/:id/plugins/:plugin", middleware.RequireRole(models.RoleAdmin, models.RoleOperator), pluginService.Update)
		protected.GET("/projects/:id/snapshots", snapshotService.List)
		protected.POST("/projects/:id/snapshots", middleware.RequireRole(models.RoleAdmin, models.RoleOperator), snapshotService.TakeNow)
		protected.DELETE("/projects/:id/snapshots", middleware.RequireRole(models.RoleAdmin, models.RoleOperator), snapshotService.DeleteAll)
		protected.DELETE("/projects/:id/snapshots/:snapshot", middleware.RequireRole(models.RoleAdmin, models.RoleOperator), snapshotService.Delete)
		protected.GET("/projects/:id/snapshots/:snapshot/download", middleware.RequireRole(models.RoleAdmin, models.RoleOperator), snapshotService.Download)
		protected.POST("/projects/:id/snapshots/:snapshot/restore", middleware.RequireRole(models.RoleAdmin, models.RoleOperator), snapshotService.Restore)
		protected.GET("/hub-plugins/pages", hubPlugins.ListPages)
		hubPluginRoutes := protected.Group("/hub-plugins")
		hubPluginRoutes.Use(middleware.RequireRole(models.RoleAdmin))
		{
			hubPluginRoutes.GET("", hubPlugins.List)
			hubPluginRoutes.POST("/:id/install", hubPlugins.Install)
			hubPluginRoutes.POST("/:id/update", hubPlugins.Update)
			hubPluginRoutes.PUT("/:id/enabled", hubPlugins.Enabled)
			hubPluginRoutes.PUT("/:id/settings", hubPlugins.Settings)
			hubPluginRoutes.DELETE("/:id", hubPlugins.Remove)
		}
		backups := protected.Group("/hub-backups")
		backups.Use(middleware.RequireRole(models.RoleAdmin))
		{
			backups.GET("", hubBackups.Get)
			backups.PUT("/nodes", hubBackups.SetNodes)
			backups.POST("/key", hubBackups.NewKey)
			backups.POST("/key/confirm", hubBackups.ConfirmKey)
			backups.POST("/run", hubBackups.Run)
			backups.POST("/stop-waiting", hubBackups.StopWaiting)
			backups.GET("/:name/download", hubBackups.Download)
		}
		notifications := protected.Group("/notifications")
		notifications.Use(middleware.RequireRole(models.RoleAdmin))
		{
			notifications.GET("/types", notificationService.Types)
			notifications.POST("/types", notificationService.AddType)
			notifications.DELETE("/types/:id", notificationService.RemoveType)
			notifications.GET("", notificationService.List)
			notifications.POST("", notificationService.Create)
			notifications.PUT("/:id", notificationService.Update)
			notifications.DELETE("/:id", notificationService.Delete)
			notifications.POST("/:id/test", notificationService.Test)
		}
		// Everyone signed in sees whether an update exists; admins install it.
		protected.GET("/system/version", updateService.Status)
		protected.POST("/system/update", middleware.RequireRole(models.RoleAdmin), updateService.Update)
		{
			settings.POST("/verify-password", settingsHandlers.VerifyPassword)
			settings.GET("/tokens", settingsHandlers.ListTokens)
			settings.POST("/tokens", settingsHandlers.GenerateToken)
			settings.DELETE("/tokens/:id", settingsHandlers.RevokeToken)
			settings.GET("/status-page", statusService.GetSetting)
			settings.PUT("/status-page", statusService.PutSetting)
			settings.GET("/placement", placementHandlers.Get)
			settings.PUT("/placement", placementHandlers.Put)
			settings.GET("/placement/rebalance", placementHandlers.Preview)
			settings.POST("/placement/rebalance", placementHandlers.Run)
			settings.GET("/master-node", settingsHandlers.GetMasterNode)
			settings.POST("/master-node", settingsHandlers.SetMasterNode)
			settings.DELETE("/master-node", settingsHandlers.ClearMasterNode)
			settings.GET("/users", settingsHandlers.ListUsers)
			settings.POST("/users", settingsHandlers.CreateUser)
			settings.PUT("/users/:id/password", settingsHandlers.ChangePassword)
			settings.PUT("/users/:id/role", settingsHandlers.ChangeRole)
			settings.DELETE("/users/:id", settingsHandlers.DeleteUser)
			settings.DELETE("/users/:id/2fa", authHandlers.ResetTwoFactor)
		}

		// Admin only — legacy permanent token endpoint
	}

	staticDir := "./dashboard/out"
	router.Static("/_next", staticDir+"/_next")
	router.StaticFile("/favicon.ico", staticDir+"/favicon.ico")

	router.NoRoute(func(c *gin.Context) {
		path := c.Request.URL.Path

		filePath := staticDir + path
		if _, err := os.Stat(filePath); err == nil {
			c.File(filePath)
			return
		}

		indexPath := staticDir + path + "/index.html"
		if _, err := os.Stat(indexPath); err == nil {
			c.File(indexPath)
			return
		}

		c.File(staticDir + "/index.html")
	})

	addr := fmt.Sprintf(":%d", cfg.Server.Port)
	log.Printf("Hub starting on port %d", cfg.Server.Port)
	log.Printf("VPN networks: %v", cfg.Server.VPNNetworks)
	log.Printf("Dashboard available at http://localhost:%d", cfg.Server.Port)

	srv := &http.Server{
		Addr:         addr,
		Handler:      router,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	// On SIGTERM (systemctl stop/restart) stop serving, then shut the embedded database down cleanly
	done := make(chan struct{})
	go func() {
		stop := make(chan os.Signal, 1)
		signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
		<-stop
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
		hubPlugins.Close()
		if err := pgServer.Stop(); err != nil {
			log.Printf("Stopping the embedded database: %v", err)
		}
		close(done)
	}()

	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		pgServer.Stop()
		log.Fatalf("Failed to start server: %v", err)
	}
	<-done
}

func loadConfig() *Config {
	cfg := &Config{}

	// Server config from env
	cfg.Server.Port = getEnvAsInt("SERVER_PORT", 8080)
	cfg.Server.VPNNetworks = getEnvAsStringSlice("VPN_NETWORKS", []string{"10.100.0.0/24", "127.0.0.0/8", "::1/128"})
	cfg.Server.TrustedProxies = getEnvAsStringSlice("TRUSTED_PROXIES", []string{"127.0.0.1", "::1"})
	cfg.Server.HubURL = getEnv("HUB_URL", getEnv("PUBLIC_URL", ""))

	// Database config from env
	cfg.Database.Host = getEnv("DB_HOST", "localhost")
	cfg.Database.Port = getEnvAsInt("DB_PORT", 5432)
	cfg.Database.User = getEnv("DB_USER", "asdl")
	cfg.Database.Password = getEnv("DB_PASSWORD", "dbpass123")
	cfg.Database.Name = getEnv("DB_NAME", "asdl_hub")
	cfg.Database.SSLMode = getEnv("DB_SSLMODE", "disable")

	return cfg
}

// Helper functions for environment variables
func getEnv(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

func getEnvAsInt(key string, defaultValue int) int {
	if value := os.Getenv(key); value != "" {
		if intVal, err := strconv.Atoi(value); err == nil {
			return intVal
		}
	}
	return defaultValue
}

func getEnvAsStringSlice(key string, defaultValue []string) []string {
	if value := os.Getenv(key); value != "" {
		var result []string
		for _, v := range strings.Split(value, ",") {
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				result = append(result, trimmed)
			}
		}
		if len(result) > 0 {
			return result
		}
	}
	return defaultValue
}
