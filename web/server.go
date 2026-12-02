// Package web provides a web interface for monitoring and controlling the thermostat.
package web

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chasefleming/elem-go"
	"github.com/chasefleming/elem-go/attrs"
	homekitqr "github.com/kradalby/homekit-qr"
	"github.com/kradalby/kra/assets"
	"github.com/kradalby/kra/htmx"
	"github.com/kradalby/kra/htmxjs"
	"github.com/kradalby/kra/web"
	"tailscale.com/util/eventbus"

	"github.com/kradalby/nefit-homekit/config"
	"github.com/kradalby/nefit-homekit/events"
)

//go:embed static
var staticFS embed.FS

const (
	modeOff  = "off"
	modeHeat = "heat"

	// maxFormBodySize bounds request bodies for form-parsing handlers to
	// avoid memory exhaustion (gosec G120).
	maxFormBodySize = 1 << 20 // 1 MiB

	// cssHomeKitInstructions is the CSS class for the HomeKit pairing hints.
	cssHomeKitInstructions = "homekit-instructions"
)

// Server manages the web interface.
type Server struct {
	cfg     *config.Config
	logger  *slog.Logger
	bus     *events.Bus
	client  *eventbus.Client
	kraweb  *web.KraWeb
	static  *assets.Set
	ctx     context.Context
	cancel  context.CancelFunc
	qrCode  string
	setupID string

	// startedAt is when the server was constructed, for the debug page's
	// uptime readout.
	startedAt time.Time

	state      atomic.Pointer[snapshot]
	sseClients atomic.Int64

	// serve runs the HTTP server until its context ends; tests stub it.
	serve func(context.Context) error

	// states exists from New on: the bus drops repeated states, so a status
	// published before a later subscription would never come again.
	states *eventbus.Subscriber[events.StateUpdateEvent]
	wg     sync.WaitGroup
}

// snapshot is an immutable view of the latest state. next is closed when a
// newer snapshot replaces this one, waking every SSE stream at once without
// per-client channels to register, fill or close.
type snapshot struct {
	ev   *events.StateUpdateEvent // nil until the first update
	next chan struct{}
}

// New creates a new web server.
func New(cfg *config.Config, logger *slog.Logger, bus *events.Bus) (*Server, error) {
	if cfg == nil {
		return nil, fmt.Errorf("config is required")
	}
	if logger == nil {
		return nil, fmt.Errorf("logger is required")
	}
	if bus == nil {
		return nil, fmt.Errorf("eventbus is required")
	}

	ctx, cancel := context.WithCancel(context.Background())

	// Get eventbus client
	client, err := bus.Client(events.ClientWeb)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to get eventbus client: %w", err)
	}

	// Generate QR code
	qrConfig := homekitqr.QRCodeConfig{
		PairingCode: cfg.HAPPin,
		SetupID:     cfg.NefitSerial,
		Category:    homekitqr.CategoryThermostat,
	}
	qrCodeStr, err := homekitqr.GenerateQRTerminal(qrConfig)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to generate QR code: %w", err)
	}

	static, err := assets.New(staticFS, assets.Config{Prefix: "/static/", Roots: []string{"static"}})
	if err != nil {
		cancel()
		return nil, fmt.Errorf("loading static files: %w", err)
	}

	stdLogger := log.New(os.Stdout, "kraweb: ", log.LstdFlags)
	kraConfig := web.ServerConfig{
		Hostname:        cfg.TailscaleHostname,
		LocalAddr:       cfg.WebAddrPort().String(),
		AuthKey:         cfg.TailscaleAuthKey,
		EnableTailscale: cfg.TailscaleAuthKey != "",
	}

	kraOptions := []web.Option{
		web.WithStdLogger(stdLogger),
		web.WithLogger(logger),
	}

	if cfg.TailscaleStateDir != "" {
		if err := os.MkdirAll(cfg.TailscaleStateDir, 0o700); err != nil {
			cancel()
			return nil, fmt.Errorf("failed to create tailscale state dir: %w", err)
		}
		kraOptions = append(kraOptions, web.WithTailscaleStateDir(cfg.TailscaleStateDir))
	}

	krawebServer, err := web.NewServer(
		kraConfig,
		kraOptions...,
	)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to configure web server: %w", err)
	}

	s := &Server{
		cfg:       cfg,
		logger:    logger,
		bus:       bus,
		client:    client,
		kraweb:    krawebServer,
		static:    static,
		ctx:       ctx,
		cancel:    cancel,
		qrCode:    qrCodeStr,
		setupID:   cfg.NefitSerial,
		startedAt: time.Now(),
	}
	s.state.Store(&snapshot{next: make(chan struct{})})
	s.serve = s.kraweb.ListenAndServe
	s.states = eventbus.Subscribe[events.StateUpdateEvent](client)

	// Register routes with kraweb
	s.kraweb.Handle("/", http.HandlerFunc(s.handleIndex))
	s.kraweb.Handle("/api/mode", http.HandlerFunc(s.handleSetMode))
	s.kraweb.Handle("/api/temperature", http.HandlerFunc(s.handleSetTemperature))
	s.kraweb.Handle("/events", http.HandlerFunc(s.handleSSE))
	s.kraweb.Handle("/qrcode", http.HandlerFunc(s.handleQRCode))
	s.kraweb.Handle("/debug/eventbus", http.HandlerFunc(s.handleEventBusDebug))
	s.kraweb.Handle("/health", http.HandlerFunc(s.handleHealth))
	s.kraweb.Handle("GET /static/", static.Handler())
	s.kraweb.Handle("GET "+htmxjs.Prefix, htmxjs.Handler())

	// nil without tsnet.
	if dh := s.kraweb.DebugHandler(); dh != nil {
		dh.URL("/debug/eventbus", "EventBus")
	}

	logger.Info(
		"web server created",
		slog.String("addr", cfg.WebAddrPort().String()),
		slog.String("bridge_name", cfg.BridgeName),
	)

	return s, nil
}

// Start starts the web server and begins handling events.
func (s *Server) Start() error {
	s.logger.Info("starting web server")

	s.wg.Go(s.handleStateUpdates)

	// Start kraweb in background
	go func() {
		s.logger.Info(
			"web interface",
			slog.String("addr", s.cfg.WebAddrPort().String()),
			slog.String("tailscale_hostname", s.cfg.TailscaleHostname),
		)
		if err := s.serve(s.ctx); err != nil {
			s.logger.Error("web server error", slog.Any("error", err))
		}
	}()

	s.logger.Info("web server started successfully")
	return nil
}

// handleStateUpdates broadcasts state update events to SSE clients.
func (s *Server) handleStateUpdates() {
	for {
		select {
		case event := <-s.states.Events():
			s.updateState(event)
		case <-s.ctx.Done():
			s.logger.Info("stopping state update handler")
			return
		}
	}
}

// updateState publishes event as the latest snapshot and wakes SSE streams.
func (s *Server) updateState(event events.StateUpdateEvent) {
	old := s.state.Swap(&snapshot{ev: &event, next: make(chan struct{})})
	close(old.next)

	s.logger.Debug(
		"state updated",
		slog.Float64("current_temp", event.CurrentTemperature),
		slog.Float64("target_temp", event.TargetTemperature),
		slog.Bool("heating", event.HeatingActive),
	)
}

// writeBytes writes b to w, logging any error. HTTP response writes are
// best-effort: a failure means the client went away, which is not actionable.
func (s *Server) writeBytes(w http.ResponseWriter, b []byte) {
	if _, err := w.Write(b); err != nil {
		s.logger.Debug("failed to write HTTP response", slog.Any("error", err))
	}
}

// handleIndex serves the main thermostat UI.
func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	html := s.renderThermostatUI(s.state.Load().ev)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	s.writeBytes(w, []byte(html))
}

// handleSSE handles Server-Sent Events for real-time updates.
func (s *Server) handleSSE(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Set SSE headers
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Streaming not supported", http.StatusInternalServerError)
		return
	}

	s.sseClients.Add(1)
	defer s.sseClients.Add(-1)

	// Each pass sends the newest snapshot, so a slow client skips states it
	// missed rather than falling behind on stale ones.
	snap := s.state.Load()
	for {
		if snap.ev != nil {
			data, err := json.Marshal(snap.ev)
			if err != nil {
				s.logger.Error("failed to marshal event", slog.Any("error", err))
			} else {
				if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
					s.logger.Debug("sse write failed", slog.Any("error", err))
					return
				}
				flusher.Flush()
			}
		}

		select {
		case <-snap.next:
			snap = s.state.Load()
		case <-r.Context().Done():
			return
		case <-s.ctx.Done():
			return
		}
	}
}

// handleSetTemperature handles temperature change requests via HTMX.
func (s *Server) handleSetTemperature(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxFormBodySize)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form data", http.StatusBadRequest)
		return
	}

	tempStr := r.FormValue("temperature")
	temp, err := strconv.ParseFloat(tempStr, 64)
	if err != nil {
		http.Error(w, "Invalid temperature value", http.StatusBadRequest)
		return
	}

	// Validate temperature range
	if temp < 10.0 || temp > 30.0 {
		http.Error(w, "Temperature out of range (10-30°C)", http.StatusBadRequest)
		return
	}

	// Publish command event
	event := events.CommandEvent{
		Source:            events.SourceWeb,
		CommandType:       events.CommandTypeSetTemperature,
		TargetTemperature: &temp,
	}
	if err := s.bus.PublishCommand(s.client, event); err != nil {
		http.Error(w, "Shutting down", http.StatusServiceUnavailable)
		return
	}

	s.logger.Info(
		"temperature changed via web",
		slog.Float64("temperature", temp),
	)

	w.WriteHeader(http.StatusOK)
	s.writeBytes(w, []byte("OK"))
}

// handleSetMode handles mode change requests via HTMX.
func (s *Server) handleSetMode(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxFormBodySize)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form data", http.StatusBadRequest)
		return
	}

	mode := r.FormValue("mode")
	if mode != modeOff && mode != modeHeat {
		http.Error(w, "Invalid mode (must be 'off' or 'heat')", http.StatusBadRequest)
		return
	}

	// Publish command event
	event := events.CommandEvent{
		Source:      events.SourceWeb,
		CommandType: events.CommandTypeSetMode,
		Mode:        &mode,
	}
	if err := s.bus.PublishCommand(s.client, event); err != nil {
		http.Error(w, "Shutting down", http.StatusServiceUnavailable)
		return
	}

	s.logger.Info(
		"mode changed via web",
		slog.String("mode", mode),
	)

	w.WriteHeader(http.StatusOK)
	s.writeBytes(w, []byte("OK"))
}

// handleEventBusDebug shows EventBus statistics and recent events.
func (s *Server) handleEventBusDebug(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	html := s.renderEventBusDebug()

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	s.writeBytes(w, []byte(html))
}

// handleHealth returns server health status.
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	s.writeBytes(w, []byte(`{"status":"ok"}`))
}

// publishConnectionStatus publishes a connection status event.
func (s *Server) publishConnectionStatus(status events.ConnectionStatus, errMsg string) {
	event := events.ConnectionStatusEvent{
		Component: events.SourceWeb,
		Status:    status,
		Error:     errMsg,
	}
	s.bus.PublishConnectionStatus(s.client, event)
}

// handleQRCode serves the HomeKit QR code page.
func (s *Server) handleQRCode(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	html := elem.Html(
		nil,
		elem.Head(
			nil,
			elem.Title(nil, elem.Text("HomeKit Setup QR Code")),
			elem.Style(nil, elem.Text(`
				body {
					font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif;
					max-width: 800px;
					margin: 50px auto;
					padding: 20px;
					text-align: center;
				}
				.qr-container {
					background: white;
					padding: 30px;
					border-radius: 10px;
					box-shadow: 0 2px 10px rgba(0,0,0,0.1);
					margin: 20px 0;
				}
				pre {
					font-size: 10px;
					line-height: 10px;
					display: inline-block;
					background: white;
					padding: 10px;
					border: 2px solid #007AFF;
					border-radius: 5px;
				}
				.setup-code {
					font-size: 32px;
					font-weight: bold;
					color: #007AFF;
					margin: 20px 0;
					letter-spacing: 2px;
				}
				.instructions {
					color: #666;
					margin: 20px 0;
					line-height: 1.6;
				}
			`)),
		),
		elem.Body(
			nil,
			elem.H1(nil, elem.Text("HomeKit Setup")),
			elem.Div(
				attrs.Props{attrs.Class: "qr-container"},
				elem.H2(nil, elem.Text("Setup Code")),
				elem.Div(
					attrs.Props{attrs.Class: "setup-code"},
					elem.Text(homekitqr.FormatPairingCode(s.cfg.HAPPin)),
				),
				elem.Div(
					attrs.Props{attrs.Class: "instructions"},
					elem.P(nil, elem.Text("Scan this QR code with your iPhone's camera or Home app:")),
				),
				elem.Pre(nil, elem.Text(s.qrCode)),
				elem.Div(
					attrs.Props{attrs.Class: "instructions"},
					elem.P(nil, elem.Text("Or manually enter the setup code above in the Home app.")),
				),
			),
		),
	)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write([]byte(html.Render())); err != nil {
		s.logger.Error("failed to write QR code response", slog.Any("error", err))
	}
}

// Close gracefully shuts down the web server.
func (s *Server) Close() error {
	s.logger.Info("shutting down web server")

	s.publishConnectionStatus(events.ConnectionStatusDisconnected, "")

	// Ends SSE streams along with the background goroutines.
	s.cancel()
	s.wg.Wait()
	s.states.Close()

	s.logger.Info("web server shut down complete")
	return nil
}

// renderThermostatUI renders the main thermostat UI using elem-go.
func (s *Server) renderThermostatUI(state *events.StateUpdateEvent) string {
	currentTemp := "N/A"
	targetTemp := "20.0"
	heating := false
	mode := modeHeat

	if state != nil {
		currentTemp = fmt.Sprintf("%.1f°C", state.CurrentTemperature)
		targetTemp = fmt.Sprintf("%.1f", state.TargetTemperature)
		heating = state.HeatingActive
		mode = state.Mode
	}

	heatingStatus := "Off"
	heatingClass := "status-off"
	if heating {
		heatingStatus = "Heating"
		heatingClass = "status-heating"
	}

	containerChildren := []elem.Node{
		elem.H1(nil, elem.Text(s.thermostatTitle())),
	}

	if banner := s.renderHomekitBanner(); banner != nil {
		containerChildren = append(containerChildren, banner)
	}

	containerChildren = append(
		containerChildren,
		elem.Div(
			attrs.Props{attrs.Class: "status-card"},
			elem.Div(
				attrs.Props{attrs.Class: "temp-display"},
				elem.Div(
					attrs.Props{attrs.Class: "current-temp"},
					elem.Span(attrs.Props{attrs.Class: "label"}, elem.Text("Current")),
					elem.Span(attrs.Props{attrs.Class: "value", attrs.ID: "current-temp"}, elem.Text(currentTemp)),
				),
				elem.Div(attrs.Props{attrs.Class: heatingClass, attrs.ID: "heating-status"}, elem.Text(heatingStatus)),
			),
		),

		elem.Div(
			attrs.Props{attrs.Class: "control-card"},
			elem.H2(nil, elem.Text("Target Temperature")),
			elem.Div(
				nil,
				// The request sits on the slider: htmx sends from the element
				// that holds hx-post, so a trigger alone posted nothing.
				elem.Input(htmx.HX{Post: "/api/temperature", Trigger: "change", Target: "#response"}.Apply(attrs.Props{
					attrs.Type:  "range",
					attrs.Name:  "temperature",
					attrs.Min:   "10",
					attrs.Max:   "30",
					attrs.Step:  "0.5",
					attrs.Value: targetTemp,
					attrs.ID:    "temp-slider",
				})),
				elem.Div(attrs.Props{attrs.Class: "temp-value", attrs.ID: "target-temp"}, elem.Text(targetTemp+"°C")),
			),

			elem.H2(nil, elem.Text("Mode")),
			elem.Form(
				htmx.HX{Post: "/api/mode", Target: "#response"}.Apply(nil),
				elem.Div(
					attrs.Props{attrs.Class: "mode-buttons"},
					elem.Button(attrs.Props{
						attrs.Type:  "submit",
						attrs.Name:  "mode",
						attrs.Value: modeHeat,
						attrs.Class: func() string {
							if mode == modeHeat {
								return "mode-btn active"
							}
							return "mode-btn"
						}(),
					}, elem.Text("Heat")),
					elem.Button(attrs.Props{
						attrs.Type:  "submit",
						attrs.Name:  "mode",
						attrs.Value: modeOff,
						attrs.Class: func() string {
							if mode == modeOff {
								return "mode-btn active"
							}
							return "mode-btn"
						}(),
					}, elem.Text("Off")),
				),
			),

			elem.Div(attrs.Props{attrs.ID: "response"}),
		),

		elem.Div(
			attrs.Props{attrs.Class: "links"},
			elem.A(attrs.Props{attrs.Href: "/debug/eventbus"}, elem.Text("EventBus Debug")),
			elem.Text(" | "),
			elem.A(attrs.Props{attrs.Href: "/metrics"}, elem.Text("Metrics")),
		),
	)

	return elem.Html(
		nil,
		elem.Head(
			nil,
			elem.Title(nil, elem.Text(s.thermostatTitle())),
			elem.Meta(attrs.Props{attrs.Charset: "utf-8"}),
			elem.Meta(attrs.Props{attrs.Name: "viewport", attrs.Content: "width=device-width, initial-scale=1"}),
			htmxjs.Script(),
			elem.Style(nil, elem.Text(s.getCSS())),
		),
		elem.Body(
			nil,
			elem.Div(
				attrs.Props{attrs.Class: "container"},
				containerChildren...,
			),

			// Load external JavaScript
			elem.Script(attrs.Props{attrs.Src: s.static.URL("app.js")}),
		),
	).Render()
}

func (s *Server) renderHomekitBanner() elem.Node {
	if s.cfg == nil || s.cfg.HAPPin == "" {
		return nil
	}

	formattedPIN := homekitqr.FormatPairingCode(s.cfg.HAPPin)

	var qrContent []elem.Node
	qrContent = append(
		qrContent,
		elem.Div(
			attrs.Props{attrs.Class: "homekit-pin"},
			elem.Span(attrs.Props{attrs.Class: "homekit-pin-label"}, elem.Text("Setup PIN")),
			elem.Span(attrs.Props{attrs.Class: "homekit-pin-value"}, elem.Text(formattedPIN)),
		),
	)

	if s.qrCode != "" {
		qrContent = append(
			qrContent,
			elem.Div(
				attrs.Props{attrs.Class: "qr-code-block"},
				elem.Pre(attrs.Props{attrs.Class: "qr-code"}, elem.Text(s.qrCode)),
			),
			elem.P(
				attrs.Props{attrs.Class: cssHomeKitInstructions},
				elem.Text("Scan the QR code from the Home app or camera on your iPhone/iPad."),
			),
		)
	} else {
		qrContent = append(
			qrContent,
			elem.P(
				attrs.Props{attrs.Class: cssHomeKitInstructions},
				elem.Text("QR code is not available on this host. Use the setup PIN above."),
			),
		)
	}

	qrContent = append(
		qrContent,
		elem.P(
			attrs.Props{attrs.Class: cssHomeKitInstructions},
			elem.Text(fmt.Sprintf("Home app → Add Accessory → More Options → Select %q.", s.accessoryDisplayName())),
		),
		elem.A(attrs.Props{attrs.Href: "/qrcode", attrs.Class: "homekit-link"}, elem.Text("Open standalone QR view")),
	)

	return elem.Details(
		attrs.Props{attrs.Class: "homekit-banner"},
		elem.Summary(
			nil,
			elem.Span(attrs.Props{attrs.Class: "homekit-summary-title"}, elem.Text("HomeKit Pairing")),
			elem.Span(attrs.Props{attrs.Class: "homekit-summary-caption"}, elem.Text("Tap to reveal setup PIN & QR code")),
		),
		elem.Div(attrs.Props{attrs.Class: "homekit-banner-content"}, qrContent...),
	)
}

// renderEventBusDebug renders the EventBus debugger interface.
func (s *Server) renderEventBusDebug() string {
	sseClientCount := s.sseClients.Load()
	currentState := s.state.Load().ev

	stateJSON := "No state available"
	if currentState != nil {
		data, err := json.MarshalIndent(currentState, "", "  ")
		if err == nil {
			stateJSON = string(data)
		}
	}

	return elem.Html(
		nil,
		elem.Head(
			nil,
			elem.Title(nil, elem.Text("EventBus Debug")),
			elem.Meta(attrs.Props{attrs.Charset: "utf-8"}),
			elem.Meta(attrs.Props{attrs.Name: "viewport", attrs.Content: "width=device-width, initial-scale=1"}),
			elem.Style(nil, elem.Text(s.getCSS())),
		),
		elem.Body(
			nil,
			elem.Div(
				attrs.Props{attrs.Class: "container"},
				elem.H1(nil, elem.Text("EventBus Debugger")),

				elem.Div(
					attrs.Props{attrs.Class: "debug-card"},
					elem.H2(nil, elem.Text("Statistics")),
					elem.Div(
						nil,
						elem.P(nil, elem.Text(fmt.Sprintf("Connected SSE Clients: %d", sseClientCount))),
						elem.P(nil, elem.Text(fmt.Sprintf("Server Uptime: %s", time.Since(s.startedAt).String()))),
					),
				),

				elem.Div(
					attrs.Props{attrs.Class: "debug-card"},
					elem.H2(nil, elem.Text("Current State")),
					elem.Pre(nil, elem.Text(stateJSON)),
				),

				elem.Div(
					attrs.Props{attrs.Class: "links"},
					elem.A(attrs.Props{attrs.Href: "/"}, elem.Text("Back to Thermostat")),
				),
			),
		),
	).Render()
}

// getCSS returns CSS styles for the UI.
func (s *Server) getCSS() string {
	return `
		* { margin: 0; padding: 0; box-sizing: border-box; }
		body {
			font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif;
			background: linear-gradient(135deg, #667eea 0%, #764ba2 100%);
			min-height: 100vh;
			padding: 20px;
		}
		.container {
			max-width: 600px;
			margin: 0 auto;
		}
		h1 {
			color: white;
			text-align: center;
			margin-bottom: 30px;
			font-size: 2em;
		}
		h2 {
			color: #333;
			margin-bottom: 15px;
			font-size: 1.2em;
		}
		.status-card, .control-card, .debug-card {
			background: white;
			border-radius: 20px;
			padding: 30px;
			margin-bottom: 20px;
			box-shadow: 0 10px 40px rgba(0,0,0,0.1);
		}
		.temp-display {
			display: flex;
			justify-content: space-between;
			align-items: center;
		}
		.current-temp {
			display: flex;
			flex-direction: column;
		}
		.current-temp .label {
			color: #666;
			font-size: 0.9em;
			margin-bottom: 5px;
		}
		.current-temp .value {
			font-size: 3em;
			font-weight: bold;
			color: #333;
		}
		.status-off {
			background: #e0e0e0;
			color: #666;
			padding: 10px 20px;
			border-radius: 20px;
			font-weight: bold;
		}
		.status-heating {
			background: linear-gradient(135deg, #f093fb 0%, #f5576c 100%);
			color: white;
			padding: 10px 20px;
			border-radius: 20px;
			font-weight: bold;
		}
		input[type="range"] {
			width: 100%;
			height: 8px;
			border-radius: 5px;
			background: #e0e0e0;
			outline: none;
			margin: 20px 0;
		}
		input[type="range"]::-webkit-slider-thumb {
			-webkit-appearance: none;
			appearance: none;
			width: 25px;
			height: 25px;
			border-radius: 50%;
			background: #667eea;
			cursor: pointer;
		}
		.temp-value {
			text-align: center;
			font-size: 1.5em;
			font-weight: bold;
			color: #667eea;
		}
		.mode-buttons {
			display: flex;
			gap: 10px;
			margin-top: 15px;
		}
		.mode-btn {
			flex: 1;
			padding: 15px;
			border: 2px solid #e0e0e0;
			background: white;
			border-radius: 10px;
			font-size: 1em;
			font-weight: bold;
			cursor: pointer;
			transition: all 0.3s;
		}
		.mode-btn:hover {
			border-color: #667eea;
		}
		.mode-btn.active {
			background: #667eea;
			color: white;
			border-color: #667eea;
		}
		.links {
			text-align: center;
			margin-top: 20px;
		}
		.links a {
			color: white;
			text-decoration: none;
			font-weight: bold;
		}
		.links a:hover {
			text-decoration: underline;
		}
		pre {
			background: #f5f5f5;
			padding: 15px;
			border-radius: 5px;
			overflow-x: auto;
			font-size: 0.9em;
		}
		#response {
			margin-top: 10px;
			padding: 10px;
			border-radius: 5px;
			text-align: center;
		}
		.homekit-banner {
			border: 2px solid #0a84ff;
			border-radius: 18px;
			background: rgba(255,255,255,0.95);
			box-shadow: 0 15px 30px rgba(15,23,42,0.15);
			margin-bottom: 24px;
		}
		.homekit-banner summary {
			cursor: pointer;
			padding: 18px 24px;
			font-weight: 600;
			display: flex;
			justify-content: space-between;
			align-items: center;
			color: #0f172a;
		}
		.homekit-banner summary::-webkit-details-marker {
			display: none;
		}
		.homekit-summary-caption {
			font-size: 0.9em;
			color: #475569;
		}
		.homekit-banner[open] summary {
			border-bottom: 1px solid #c7dbff;
		}
		.homekit-banner-content {
			padding: 20px 24px;
			display: flex;
			flex-direction: column;
			gap: 16px;
		}
		.homekit-pin {
			display: flex;
			flex-direction: column;
		}
		.homekit-pin-label {
			font-size: 0.85em;
			color: #475569;
			text-transform: uppercase;
			letter-spacing: 0.08em;
		}
		.homekit-pin-value {
			font-size: 2em;
			font-weight: 700;
			letter-spacing: 0.08em;
			color: #0f172a;
		}
		.qr-code-block {
			overflow-x: auto;
		}
		.qr-code {
			font-family: "SFMono-Regular", Consolas, monospace;
			line-height: 1;
			font-size: 8px;
			background: white;
			padding: 12px;
			border-radius: 8px;
			border: 1px solid #c7dbff;
			display: inline-block;
		}
		.homekit-instructions {
			color: #475569;
		}
		.homekit-link {
			color: #0a84ff;
			font-weight: 600;
			text-decoration: none;
		}
		.homekit-link:hover {
			text-decoration: underline;
		}
	`
}

func (s *Server) accessoryDisplayName() string {
	if s.cfg.BridgeName != "" {
		return s.cfg.BridgeName
	}
	return "Nefit Easy"
}

func (s *Server) thermostatTitle() string {
	name := s.accessoryDisplayName()
	if name == "" {
		return "Thermostat"
	}
	return fmt.Sprintf("%s Thermostat", name)
}
