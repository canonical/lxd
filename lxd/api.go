package main

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/canonical/lxd/lxd/auth"
	"github.com/canonical/lxd/lxd/auth/bearer"
	clusterConfig "github.com/canonical/lxd/lxd/cluster/config"
	"github.com/canonical/lxd/lxd/events"
	"github.com/canonical/lxd/lxd/identity"
	"github.com/canonical/lxd/lxd/metrics"
	"github.com/canonical/lxd/lxd/request"
	"github.com/canonical/lxd/lxd/response"
	"github.com/canonical/lxd/lxd/util"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/entity"
	"github.com/canonical/lxd/shared/features"
	"github.com/canonical/lxd/shared/logger"
)

func restServer(d *Daemon) *http.Server {
	/* Setup the web server */
	mux := http.NewServeMux()

	for endpoint, f := range d.gateway.HandlerFuncs(d.heartbeatHandler, d.identityCache) {
		mux.HandleFunc(endpoint, f)
	}

	endpoints := api10
	internalEndpoints := apiInternal
	if features.IsEnabled(features.ChangedBlockTracking) {
		endpoints = slices.Concat(api10, changedBlockTrackingCmds)
		internalEndpoints = slices.Concat(apiInternal, changedBlockTrackingInternalCmds)
	}

	for _, c := range endpoints {
		// Every 1.0 endpoint should have a type for the API metrics.
		if !slices.Contains(entity.APIMetricsEntityTypes(), c.MetricsType) {
			panic(`Endpoint "/1.0/` + c.Path + `" has invalid MetricsType: ` + string(c.MetricsType))
		}

		// Every endpoint action should have a valid all-projects mode.
		// The default value is allProjectsModeNotSupported.
		for _, e := range []APIEndpointAction{c.Get, c.Head, c.Put, c.Patch, c.Delete, c.Post} {
			if !slices.Contains([]allProjectsMode{allProjectsModeAllowAll, allProjectsModeDisallowRestrictedTLSClients, allProjectsModeNotSupported}, e.AllProjectsMode) {
				panic(`Endpoint "/1.0/` + c.Path + `" has invalid all-projects mode: ` + strconv.Itoa(int(e.AllProjectsMode)))
			}
		}

		d.createCmd(mux, "1.0", c)
	}

	for _, c := range internalEndpoints {
		d.createCmd(mux, "internal", c)
	}

	for _, c := range apiRoot {
		d.createCmd(mux, "", c)
	}

	// Catch-all handler for unmatched routes.
	// Track the request in API metrics and return a JSON 404 response.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		metrics.TrackStartedRequest(r, entity.TypeServer)
		logger.Info("Sending top level 404", logger.Ctx{"url": r.URL.String(), "method": r.Method, "remote": r.RemoteAddr})
		w.Header().Set("Content-Type", "application/json")
		_ = response.NotFound(nil).Render(w, r)
	})

	// Initialize API metrics with zero values.
	metrics.InitAPIMetrics()

	return &http.Server{
		Handler:           &lxdHTTPServer{r: mux, d: d},
		ConnContext:       request.SaveConnectionInContext,
		IdleTimeout:       30 * time.Second,
		ReadHeaderTimeout: util.HTTPServerReadTimeout,
		MaxHeaderBytes:    util.HTTPServerMaxHeaderBytes,
	}
}

// isBrowserClient checks if the request is coming from a browser client.
func isBrowserClient(r *http.Request) bool {
	// Check if the User-Agent starts with "Mozilla" which is common for browsers.
	return strings.HasPrefix(r.Header.Get("User-Agent"), "Mozilla")
}

func metricsServer(d *Daemon) *http.Server {
	/* Setup the web server */
	mux := http.NewServeMux()

	mux.HandleFunc("/{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = response.SyncResponse(true, []string{"/1.0"}).Render(w, r)
	})

	for endpoint, f := range d.gateway.HandlerFuncs(d.heartbeatHandler, d.identityCache) {
		mux.HandleFunc(endpoint, f)
	}

	d.createCmd(mux, "1.0", api10Cmd)
	d.createCmd(mux, "1.0", metricsCmd)

	// Catch-all handler for unmatched routes.
	// Track the request in API metrics and return a JSON 404 response.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		metrics.TrackStartedRequest(r, entity.TypeServer)
		logger.Info("Sending top level 404", logger.Ctx{"url": r.URL.String(), "method": r.Method, "remote": r.RemoteAddr})
		w.Header().Set("Content-Type", "application/json")
		_ = response.NotFound(nil).Render(w, r)
	})

	return &http.Server{
		Handler:           &lxdHTTPServer{r: mux, d: d},
		IdleTimeout:       30 * time.Second,
		ReadHeaderTimeout: util.HTTPServerReadTimeout,
		ReadTimeout:       util.HTTPServerReadTimeout,
		WriteTimeout:      30 * time.Second,
		MaxHeaderBytes:    util.HTTPServerMaxHeaderBytes,
	}
}

type lxdHTTPServer struct {
	r *http.ServeMux
	d *Daemon
}

func (s *lxdHTTPServer) ServeHTTP(rw http.ResponseWriter, req *http.Request) {
	if !strings.HasPrefix(req.URL.Path, "/internal") {
		<-s.d.setupChan

		// Set CORS headers, unless this is an internal request.
		setCORSHeaders(rw, req, s.d.State().GlobalConfig)
	}

	// OPTIONS request don't need any further processing
	if req.Method == "OPTIONS" {
		return
	}

	// Call the original server
	s.r.ServeHTTP(rw, req)
}

func setCORSHeaders(rw http.ResponseWriter, req *http.Request, config *clusterConfig.Config) {
	allowedOrigin := config.HTTPSAllowedOrigin()
	origin := req.Header.Get("Origin")
	if allowedOrigin != "" && origin != "" {
		rw.Header().Set("Access-Control-Allow-Origin", allowedOrigin)
	}

	allowedMethods := config.HTTPSAllowedMethods()
	if allowedMethods != "" && origin != "" {
		rw.Header().Set("Access-Control-Allow-Methods", allowedMethods)
	}

	allowedHeaders := config.HTTPSAllowedHeaders()
	if allowedHeaders != "" && origin != "" {
		rw.Header().Set("Access-Control-Allow-Headers", allowedHeaders)
	}

	allowedCredentials := config.HTTPSAllowedCredentials()
	if allowedCredentials {
		rw.Header().Set("Access-Control-Allow-Credentials", "true")
	}
}

// handleUIAccessLink sets the session cookie if the request represents an initial UI  access link.
func handleUIAccessLink(w http.ResponseWriter, r *http.Request, clusterUUID string, identityCache *identity.Cache, eventsServer *events.Server) error {
	isTokenRequest, location, token, subject := bearer.IsAPIRequest(r, clusterUUID)
	if !isTokenRequest || location != auth.TokenLocationQuery {
		// Do nothing if no token was sent, or if a token was set as a bearer token or cookie.
		return nil
	}

	// Authenticate the token. By specifying the location as "query", only the initial UI token secret
	// will be used to verify the token. The audit context has already been
	// initialised by the root REST handler.
	requestorArgs, err := bearer.Authenticate(r.Context(), subject, token, auth.TokenLocationQuery, identityCache, eventsServer.SendSecurity)
	if err != nil || requestorArgs == nil || requestorArgs.ExpiresAt == nil {
		// Just return a generic error because errors are shown via the UI instead.
		return api.NewGenericStatusError(http.StatusForbidden)
	}

	http.SetCookie(w, &http.Cookie{
		Name:     bearer.CookieNameSession,
		Value:    token,
		Path:     "/",
		Secure:   true, // Only send the cookie over HTTPS.
		HttpOnly: true, // Do not allow JavaScript to access the cookie.
		SameSite: http.SameSiteStrictMode,
		MaxAge:   int(time.Until(*requestorArgs.ExpiresAt).Seconds()),
	})

	// Prevent caching of the response containing a session cookie.
	w.Header().Set("Cache-Control", "no-store")

	// Never send a Referer header when navigating away from this site
	// to avoid leaking URL / query params.
	w.Header().Set("Referrer-Policy", "no-referrer")

	return nil
}
