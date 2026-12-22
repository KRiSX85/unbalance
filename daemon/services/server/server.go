package server

import (
	"embed"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"github.com/gorilla/websocket"
	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"

	"unbalance/daemon/common"
	"unbalance/daemon/domain"
	"unbalance/daemon/logger"
	"unbalance/daemon/services/core"
	web "unbalance/ui"
)

var upgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,
	// Reject browsers that don't send Origin and any cross-host upgrade
	// attempt regardless of the auth state. Proxy-forwarded host headers are
	// honored so TLS-terminating reverse proxies can preserve the public host.
	CheckOrigin: func(r *http.Request) bool {
		origin := r.Header.Get("Origin")
		if origin == "" {
			return false
		}
		u, err := url.Parse(origin)
		if err != nil || u.Host == "" {
			return false
		}
		return strings.EqualFold(u.Host, requestExternalHost(r))
	},
}

type Server struct {
	ctx           *domain.Context
	core          *core.Core
	engine        *echo.Echo
	ws            *websocket.Conn
	wsSession     string
	wsMu          sync.Mutex
	broadcastChan chan any
	sessions      map[string]session
	sessionMu     sync.Mutex
	limiter       map[string]loginAttempt
	limiterMu     sync.Mutex

	// setupMu guards the setup code and serializes password setup.
	setupMu       sync.Mutex
	setupCode     string
	setupFailures int

	// savePasswordHash stores a new password hash in the plugin's settings.
	savePasswordHash func(hash string) error
}

func Create(ctx *domain.Context, core *core.Core) *Server {
	return &Server{
		ctx:              ctx,
		core:             core,
		broadcastChan:    ctx.Hub.Sub("socket:broadcast"),
		sessions:         newSessionStore(),
		limiter:          newLoginLimiter(),
		savePasswordHash: core.SetAuth,
	}
}

func (s *Server) Start() error {
	if err := s.loadSessions(); err != nil {
		logger.Yellow("unable to load auth sessions: %s", err)
	}

	s.prepareSetupCode()

	s.engine = s.routes()

	port := fmt.Sprintf(":%s", s.ctx.Port)
	go func() {
		err := s.engine.Start(port)
		if err != nil {
			logger.Red("unable to start http server: %s", err)
			os.Exit(1)
		}
	}()

	go s.onBroadcast()
	go s.pruneSessions()

	logger.Blue("started service server (listening http on %s) ...", port)

	return nil
}

// routes builds the HTTP handler: the embedded page, the websocket and the
// API. The page and the API share an origin, so no CORS headers are sent.
func (s *Server) routes() *echo.Echo {
	e := echo.New()

	e.HideBanner = true

	e.Use(middleware.Recover())
	e.Use(middleware.GzipWithConfig(middleware.GzipConfig{
		Skipper: skipGzipForWebsocket,
	}))
	// e.Use(middleware.Logger())

	// serves index.html and favicon related assets on the root path (coming from public folder, built into dist folder)
	e.Use(middleware.StaticWithConfig(middleware.StaticConfig{
		Root:       "dist",       // This is the path to your SPA build folder, the folder that is created from running "npm build"
		Index:      "index.html", // This is the default html page for your SPA
		Browse:     false,
		HTML5:      true,
		Filesystem: http.FS(web.Dist),
		Skipper:    skipStaticForAPIAndWebsocket,
	}))

	e.GET("/assets/*", echo.WrapHandler(assetsHandler(web.Dist)))

	e.GET("/ws", s.wsHandler)

	api := e.Group(common.APIEndpoint)
	api.GET("/auth/status", s.authStatus)
	api.POST("/auth/login", s.login)
	api.POST("/auth/setup", s.setup)
	api.POST("/auth/logout", s.logout, s.requireAuth, s.requireCSRF)

	protected := e.Group(common.APIEndpoint, s.requireAuth)
	protected.GET("/config", s.getConfig)
	protected.GET("/state", s.getState)
	protected.GET("/storage", s.getStorage)
	protected.GET("/operation", s.getOperation)
	protected.GET("/history", s.getHistory)

	protected.GET("/tree/:route", s.getTree)
	protected.GET("/locate/:route", s.locate)
	protected.GET("/size/:route", s.size)
	protected.GET("/auto-gather/scan", s.autoGatherScan)
	protected.GET("/auto-gather/library", s.autoGatherLibrary)
	protected.POST("/auto-gather/canonical-plan", s.autoGatherCanonicalPlan, s.requireCSRF)
	protected.POST("/auto-gather/dry-run/start", s.autoGatherDryRunStart, s.requireCSRF)
	protected.POST("/auto-gather/dry-run/stop", s.autoGatherDryRunStop, s.requireCSRF)
	protected.GET("/auto-gather/dry-run/status", s.autoGatherDryRunStatus)
	protected.POST("/auto-gather/real/prepare", s.autoGatherRealPrepare, s.requireCSRF)
	protected.POST("/auto-gather/real/execute", s.autoGatherRealExecute, s.requireCSRF)
	protected.POST("/auto-gather/real/cancel", s.autoGatherRealCancel, s.requireCSRF)
	protected.POST("/auto-gather/real/stop", s.autoGatherRealStop, s.requireCSRF)
	protected.GET("/auto-gather/real/status", s.autoGatherRealStatus)
	protected.POST("/auto-gather/controlled/start", s.autoGatherControlledStart, s.requireCSRF)
	protected.POST("/auto-gather/controlled/stop", s.autoGatherControlledStop, s.requireCSRF)
	protected.POST("/auto-gather/controlled/reset", s.autoGatherControlledReset, s.requireCSRF)
	protected.POST("/auto-gather/controlled/acknowledge", s.autoGatherControlledAcknowledge, s.requireCSRF)
	protected.GET("/auto-gather/controlled/status", s.autoGatherControlledStatus)
	protected.GET("/auto-gather/schedule", s.autoGatherScheduleGet)
	protected.GET("/auto-gather/array-gate", s.autoGatherArrayGate)
	protected.PUT("/auto-gather/schedule", s.autoGatherScheduleSet, s.requireCSRF)
	protected.GET("/logs", s.getLog)
	protected.PUT("/config/dryRun", s.toggleDryRun, s.requireCSRF)
	protected.PUT("/config/notifyPlan", s.setNotifyPlan, s.requireCSRF)
	protected.PUT("/config/notifyTransfer", s.setNotifyTransfer, s.requireCSRF)
	protected.PUT("/config/reservedSpace", s.setReservedSpace, s.requireCSRF)
	protected.PUT("/config/rsyncArgs", s.setRsyncArgs, s.requireCSRF)
	protected.PUT("/config/verbosity", s.setVerbosity, s.requireCSRF)
	protected.PUT("/config/refreshRate", s.setRefreshRate, s.requireCSRF)
	protected.PUT("/config/logLines", s.setLogLines, s.requireCSRF)
	protected.PUT("/config/tvLibraryPath", s.setTvLibraryPath, s.requireCSRF)

	return e
}

func assetsHandler(content embed.FS) http.Handler {
	fsys, err := fs.Sub(content, "dist")
	if err != nil {
		panic(err)
	}
	return http.FileServer(http.FS(fsys))
}

func skipGzipForWebsocket(c echo.Context) bool {
	if c.Request() == nil {
		return false
	}
	if strings.EqualFold(c.Request().Header.Get("Upgrade"), "websocket") {
		return true
	}
	path := c.Request().URL.Path
	return path == "/ws" || strings.HasSuffix(path, "/ws")
}

func skipStaticForAPIAndWebsocket(c echo.Context) bool {
	if c.Request() == nil {
		return false
	}
	path := c.Request().URL.Path
	if path == "/ws" || strings.HasPrefix(path, "/ws?") {
		return true
	}
	return strings.HasPrefix(path, common.APIEndpoint)
}

func isSPAClientPath(p string) bool {
	p = strings.TrimSpace(p)
	if q := strings.IndexByte(p, '?'); q >= 0 {
		p = p[:q]
	}
	p = strings.TrimSuffix(p, "/")
	if p == "" {
		p = "/"
	}
	switch p {
	case "/", "/login", "/auto-gather", "/history", "/settings", "/logs", "/log", "/scatter", "/gather":
		return true
	}
	return strings.HasPrefix(p, "/scatter/") ||
		strings.HasPrefix(p, "/gather/") ||
		strings.HasPrefix(p, "/settings/")
}

func websocketReadIsBenignClose(err error) bool {
	if err == nil {
		return true
	}
	return websocket.IsCloseError(err,
		websocket.CloseNormalClosure,
		websocket.CloseGoingAway,
		websocket.CloseNoStatusReceived,
	)
}

func requestExternalOrigin(r *http.Request) string {
	host := requestExternalHost(r)
	if host == "" {
		return ""
	}

	return requestExternalProto(r) + "://" + host
}

func requestExternalHost(r *http.Request) string {
	if host := firstHeaderValue(r.Header.Get("X-Forwarded-Host")); host != "" {
		return host
	}

	if host := forwardedParam(r.Header.Get("Forwarded"), "host"); host != "" {
		return host
	}

	return r.Host
}

func requestExternalProto(r *http.Request) string {
	if proto := normalizeRequestProto(firstHeaderValue(r.Header.Get("X-Forwarded-Proto"))); proto != "" {
		return proto
	}

	if proto := normalizeRequestProto(forwardedParam(r.Header.Get("Forwarded"), "proto")); proto != "" {
		return proto
	}

	if r.TLS != nil {
		return "https"
	}

	return "http"
}

func requestExternalSecure(r *http.Request) bool {
	return requestExternalProto(r) == "https"
}

func firstHeaderValue(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}

	value = strings.Split(value, ",")[0]
	return strings.Trim(strings.TrimSpace(value), "\"")
}

func forwardedParam(value string, key string) string {
	value = firstHeaderValue(value)
	if value == "" {
		return ""
	}

	key = strings.ToLower(key)
	for _, part := range strings.Split(value, ";") {
		name, val, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok || strings.ToLower(strings.TrimSpace(name)) != key {
			continue
		}

		return strings.Trim(strings.TrimSpace(val), "\"")
	}

	return ""
}

func normalizeRequestProto(proto string) string {
	switch strings.ToLower(strings.TrimSpace(proto)) {
	case "http", "https":
		return strings.ToLower(strings.TrimSpace(proto))
	case "ws":
		return "http"
	case "wss":
		return "https"
	default:
		return ""
	}
}

func (s *Server) wsHandler(c echo.Context) error {
	if err := s.validateWebsocketRequest(c); err != nil {
		return err
	}

	// Capture the session id from the cookie so the read loop and the
	// session-revocation hooks can identify which connection belongs to
	// which session. Empty when auth is disabled — sessionStillValid skips
	// the per-message check in that case.
	var sessionID string
	if cookie, err := c.Cookie(sessionCookieName); err == nil {
		sessionID = cookie.Value
	}

	conn, err := upgrader.Upgrade(c.Response(), c.Request(), nil)
	if err != nil {
		logger.Red("unable to upgrade websocket: %s", err)
		return err
	}
	defer conn.Close()

	s.wsMu.Lock()
	s.ws = conn
	s.wsSession = sessionID
	s.wsMu.Unlock()

	err = s.wsRead(conn, sessionID)
	if err != nil && !websocketReadIsBenignClose(err) {
		logger.Red("unable to read websocket message: %s", err)
	}
	// Upgrade hijacks the HTTP connection. Returning an error here would
	// make Echo write an HTTP status/body onto that hijacked connection
	// (WriteHeader/Write after a normal browser refresh close 1001).
	return nil
}

func (s *Server) wsRead(conn *websocket.Conn, sessionID string) (err error) {
	for {
		var packet domain.Packet
		err = conn.ReadJSON(&packet)
		if err != nil {
			return err
		}

		// Re-check the session on every inbound packet so an expired,
		// logged-out, or revoked session can't keep driving destructive
		// operations through an already-upgraded connection.
		if s.authRequired() && !s.sessionStillValid(sessionID) {
			logger.Yellow("websocket session no longer valid; closing connection")
			return nil
		}

		logger.Green("packet topic:%s", packet.Topic)

		s.ctx.Hub.Pub(packet, packet.Topic)
	}
}

func (s *Server) wsWrite(packet *domain.Packet) (err error) {
	s.wsMu.Lock()
	conn := s.ws
	s.wsMu.Unlock()

	if conn == nil || conn.RemoteAddr() == nil {
		return
	}
	err = conn.WriteJSON(packet)
	return
}

func (s *Server) onBroadcast() {
	for msg := range s.broadcastChan {
		message := msg.(*domain.Packet)

		// ignore errors, browser may have disconnected
		s.wsWrite(message)
	}
}

func (s *Server) getConfig(c echo.Context) error {
	return c.JSON(200, s.core.GetConfig())
}

func (s *Server) getState(c echo.Context) error {
	return c.JSON(200, s.core.GetState())
}

func (s *Server) getStorage(c echo.Context) error {
	return c.JSON(200, s.core.GetStorage())
}

func (s *Server) getOperation(c echo.Context) error {
	return c.JSON(200, s.core.GetOperation())
}

func (s *Server) getHistory(c echo.Context) error {
	return c.JSON(200, s.core.GetHistory())
}

type QueryPath struct {
	Path string `json:"param:path"`
	ID   string `json:"query:id"`
}

func (s *Server) getTree(c echo.Context) error {
	param := c.Param("route")
	u, err := url.Parse(param)
	if err != nil {
		return err
	}

	path := filepath.Join("/", "mnt", path.Clean(u.Path))
	id := c.QueryParam("id")

	return c.JSON(200, s.core.GetTree(path, id))
}

func (s *Server) locate(c echo.Context) error {
	param := c.Param("route")
	u, err := url.Parse(param)
	if err != nil {
		return err
	}

	path := filepath.Join("/", "mnt", "user", path.Clean(u.Path))

	return c.JSON(200, s.core.Locate(path))
}

func (s *Server) size(c echo.Context) error {
	param := c.Param("route")
	u, err := url.Parse(param)
	if err != nil {
		return err
	}

	path := filepath.Join("/", "mnt", "user", path.Clean(u.Path))

	return c.JSON(200, s.core.Size(path))
}

func (s *Server) getLog(c echo.Context) error {
	return c.JSON(200, s.core.GetLog())
}

func (s *Server) autoGatherScan(c echo.Context) error {
	return c.JSON(200, s.core.ScanAutoGather())
}

func (s *Server) autoGatherLibrary(c echo.Context) error {
	view, _ := s.core.GetAutoGatherLibrary()
	return c.JSON(200, view)
}

func (s *Server) autoGatherCanonicalPlan(c echo.Context) error {
	var req domain.AutoGatherCanonicalPlanRequest
	if err := c.Bind(&req); err != nil {
		return echo.NewHTTPError(400, "invalid canonical plan request")
	}
	result := s.core.PlanAutoGatherCanonical(req)
	if result.Error != "" {
		// Validation / busy errors are client-visible; still HTTP 200 with Error
		// field so the Auto Gather UI can render the message inline.
		return c.JSON(200, result)
	}
	return c.JSON(200, result)
}

func (s *Server) autoGatherDryRunStart(c echo.Context) error {
	state, err := s.core.StartAutoGatherDryRun()
	if err != nil {
		return c.JSON(409, state)
	}
	return c.JSON(200, state)
}

func (s *Server) autoGatherDryRunStop(c echo.Context) error {
	return c.JSON(200, s.core.StopAutoGatherDryRun())
}

func (s *Server) autoGatherDryRunStatus(c echo.Context) error {
	return c.JSON(200, s.core.GetAutoGatherDryRunState())
}

func (s *Server) autoGatherRealPrepare(c echo.Context) error {
	var req domain.AutoGatherRealPrepareRequest
	if err := c.Bind(&req); err != nil {
		return echo.NewHTTPError(400, "invalid real prepare request")
	}
	return c.JSON(200, s.core.PrepareAutoGatherReal(req))
}

func (s *Server) autoGatherRealExecute(c echo.Context) error {
	var req domain.AutoGatherRealExecuteRequest
	if err := c.Bind(&req); err != nil {
		return echo.NewHTTPError(400, "invalid real execute request")
	}
	state, err := s.core.ExecuteAutoGatherReal(req)
	if err != nil {
		return c.JSON(409, state)
	}
	return c.JSON(200, state)
}

func (s *Server) autoGatherRealStop(c echo.Context) error {
	return c.JSON(200, s.core.StopAutoGatherReal())
}

func (s *Server) autoGatherRealCancel(c echo.Context) error {
	return c.JSON(200, s.core.CancelAutoGatherRealPrepare())
}

func (s *Server) autoGatherRealStatus(c echo.Context) error {
	return c.JSON(200, s.core.GetAutoGatherRealState())
}

func (s *Server) autoGatherControlledStart(c echo.Context) error {
	var req domain.AutoGatherControlledStartRequest
	if err := c.Bind(&req); err != nil {
		return echo.NewHTTPError(400, "invalid controlled start request")
	}
	state, err := s.core.StartAutoGatherControlled(req)
	if err != nil {
		return c.JSON(409, state)
	}
	return c.JSON(200, state)
}

func (s *Server) autoGatherControlledStop(c echo.Context) error {
	return c.JSON(200, s.core.StopAutoGatherControlled())
}

func (s *Server) autoGatherControlledReset(c echo.Context) error {
	var req domain.AutoGatherControlledResetRequest
	if err := c.Bind(&req); err != nil {
		return echo.NewHTTPError(400, "invalid controlled reset request")
	}
	state, err := s.core.ResetAutoGatherControlledSession(req.Confirm)
	if err != nil {
		return c.JSON(409, state)
	}
	return c.JSON(200, state)
}

func (s *Server) autoGatherControlledAcknowledge(c echo.Context) error {
	var req domain.AutoGatherControlledAcknowledgeRequest
	if err := c.Bind(&req); err != nil {
		return echo.NewHTTPError(400, "invalid acknowledge request")
	}
	state, err := s.core.AcknowledgeAutoGatherControlledInterrupted(req.Confirm)
	if err != nil {
		return c.JSON(409, state)
	}
	return c.JSON(200, state)
}

func (s *Server) autoGatherControlledStatus(c echo.Context) error {
	return c.JSON(200, s.core.GetAutoGatherControlledState())
}

// autoGatherArrayGate is read-only: it reports whether real Auto Gather work
// would be allowed right now (array, parity, disk health, Mover).
func (s *Server) autoGatherArrayGate(c echo.Context) error {
	return c.JSON(200, s.core.AutoGatherArrayGate())
}

func (s *Server) autoGatherScheduleGet(c echo.Context) error {
	return c.JSON(200, s.core.GetAutoGatherScheduleStatus())
}

func (s *Server) autoGatherScheduleSet(c echo.Context) error {
	var req domain.AutoGatherScheduleSetRequest
	if err := c.Bind(&req); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid schedule request")
	}
	status, err := s.core.SetAutoGatherSchedule(req)
	if err != nil {
		return echo.NewHTTPError(http.StatusConflict, err.Error())
	}
	return c.JSON(200, status)
}

func (s *Server) setTvLibraryPath(c echo.Context) error {
	var value string
	err := c.Bind(&value)
	if err != nil {
		return err
	}

	config, err := s.core.SetTvLibraryPath(value)
	if err != nil {
		return echo.NewHTTPError(400, err.Error())
	}

	return c.JSON(200, config)
}

func (s *Server) toggleDryRun(c echo.Context) error {
	var req domain.SetDryRunRequest
	if err := c.Bind(&req); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid dry-run request")
	}
	config, err := s.core.SetDryRun(req.DryRun, req.Confirm)
	if err != nil {
		return echo.NewHTTPError(http.StatusConflict, err.Error())
	}
	return c.JSON(200, config)
}

func (s *Server) setNotifyPlan(c echo.Context) error {
	var value int
	err := c.Bind(&value)
	if err != nil {
		return err
	}

	return c.JSON(200, s.core.SetNotifyPlan(value))
}

func (s *Server) setNotifyTransfer(c echo.Context) error {
	var value int
	err := c.Bind(&value)
	if err != nil {
		return err
	}

	return c.JSON(200, s.core.SetNotifyTransfer(value))
}

func (s *Server) setReservedSpace(c echo.Context) error {
	var params struct {
		Amount uint64 `json:"amount"`
		Unit   string `json:"unit"`
	}
	err := c.Bind(&params)
	if err != nil {
		return err
	}

	return c.JSON(200, s.core.SetReservedSpace(params.Amount, params.Unit))
}

func (s *Server) setRsyncArgs(c echo.Context) error {
	var value []string
	err := c.Bind(&value)
	if err != nil {
		return err
	}

	config, err := s.core.SetRsyncArgs(value)
	if err != nil {
		return echo.NewHTTPError(400, err.Error())
	}

	return c.JSON(200, config)
}

func (s *Server) setVerbosity(c echo.Context) error {
	var value int
	err := c.Bind(&value)
	if err != nil {
		return err
	}

	return c.JSON(200, s.core.SetVerbosity(value))
}

func (s *Server) setLogLines(c echo.Context) error {
	var value int
	err := c.Bind(&value)
	if err != nil {
		return err
	}

	return c.JSON(200, s.core.SetLogLines(value))
}

func (s *Server) setRefreshRate(c echo.Context) error {
	var value int
	err := c.Bind(&value)
	if err != nil {
		return err
	}

	return c.JSON(200, s.core.SetRefreshRate(value))
}
