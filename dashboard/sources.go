package main

import (
	"encoding/base64"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	maxSourceBody     = 256 << 10
	sourceConcurrency = 4
)

var (
	dnsLabel  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	coreToken = regexp.MustCompile(`^fl_[a-zA-Z0-9_-]{43}$`)
)

func sourceOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil ||
		u.Hostname() == "" || strings.ContainsAny(raw, "?#%") || (u.Path != "" && u.Path != "/") ||
		strings.HasSuffix(u.Host, ":") {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if ip, err := netip.ParseAddr(host); err == nil {
		host = ip.Unmap().String()
	} else {
		if len(host) > 253 || strings.ContainsAny(u.Host, "[]") {
			return ""
		}
		for label := range strings.SplitSeq(host, ".") {
			if !dnsLabel.MatchString(label) {
				return ""
			}
		}
	}
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" {
			port = "443"
		}
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 {
		return ""
	}
	return u.Scheme + "://" + net.JoinHostPort(host, strconv.Itoa(int(n)))
}

func sourceToken(path string, bridge bool) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, 4098))
	if err != nil {
		return ""
	}
	token := strings.TrimSuffix(string(data), "\n")
	if !bridge && !coreToken.MatchString(token) {
		return ""
	}
	if len(token) < 32 || len(token) > 4096 {
		return ""
	}
	for _, c := range token {
		if c < '!' || c > '~' {
			return ""
		}
	}
	return token
}

func sourceHTTPClient(limit int) *http.Client {
	return &http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			// A dial can outlive the request that started it.
			DialContext:            (&net.Dialer{Timeout: 2 * time.Second}).DialContext,
			TLSHandshakeTimeout:    2 * time.Second,
			MaxConnsPerHost:        limit,
			DisableCompression:     true,
			DisableKeepAlives:      true,
			MaxResponseHeaderBytes: 16 << 10,
		},
	}
}

func registerSources(mux *dashboardRoutes, password string) error {
	secrets := []string{password, base64.StdEncoding.EncodeToString([]byte("viewer:" + password))}
	var origins []string
	var handlers []*source
	for _, name := range []string{"CORE", "BRIDGE"} {
		prefix := "DASHBOARD_" + name
		raw, path := os.Getenv(prefix+"_URL"), os.Getenv(prefix+"_TOKEN_FILE")
		if raw == "" && path == "" {
			continue
		}
		origin := sourceOrigin(raw)
		token := sourceToken(path, name == "BRIDGE")
		if origin == "" || token == "" || slices.Contains(origins, origin) || slices.Contains(secrets, token) {
			return errors.New("invalid or reused " + prefix + " origin or credential")
		}
		origins = append(origins, origin)
		secrets = append(secrets, token)
		s := &source{
			origin: origin, token: token, bridge: name == "BRIDGE",
			slots:  make(chan struct{}, sourceConcurrency),
			client: sourceHTTPClient(sourceConcurrency),
			health: mux.monitor(strings.ToLower(name)),
		}
		handlers = append(handlers, s)
		mux.Handle("GET /api/"+strings.ToLower(name), s)
	}
	var core *source
	for _, s := range handlers {
		s.secrets = secrets
		if s.bridge {
			mux.Handle("GET "+importPath, s)
		} else {
			core = s
			s.registerLibrary(mux)
			s.registerArtwork(mux)
		}
	}
	return registerAdmin(mux.ServeMux, core)
}

type source struct {
	origin, token string
	library       string
	bridge        bool
	client        *http.Client
	slots         chan struct{}
	secrets       []string
	health        *routeHealth
}

func (s *source) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.bridge && r.URL.Path == importPath && !validImportRequest(r.Header) {
		http.Error(w, "Invalid page", http.StatusBadRequest)
		return
	}
	start := time.Now()
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
		body, result := s.load(r)
		if result == routeImportExpired {
			s.health.finish(start, routeUpstream)
			http.Error(w, "Snapshot expired", http.StatusConflict)
			return
		}
		s.health.finish(start, result)
		if result == routeOK {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
			return
		}
	default:
		s.health.finish(start, routeBusy)
	}
	http.Error(w, "Source unavailable", http.StatusBadGateway)
}

func (s *source) load(r *http.Request) ([]byte, routeResult) {
	path, limit := "/api/dashboard/v1", maxSourceBody
	paged := s.bridge && r.URL.Path == importPath
	if paged {
		path += "/imports"
	} else if s.library != "" {
		path, limit = "/api/library/list?type="+s.library, maxLibraryBody
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, s.origin+path, nil)
	if err != nil {
		return nil, requestFailure(err)
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	if paged {
		req.Header.Set("X-Flodni-Page", r.Header.Get("X-Flodni-Page"))
		if key := r.Header.Get("X-Flodni-Batch"); key != "" {
			req.Header.Set("X-Flodni-Batch", key)
		}
	}
	res, err := s.client.Do(req)
	if err != nil {
		return nil, requestFailure(err)
	}
	defer func() { _ = res.Body.Close() }()
	if paged && res.StatusCode == http.StatusConflict {
		return nil, routeImportExpired
	}
	if res.StatusCode != http.StatusOK {
		return nil, routeUpstream
	}
	if res.ContentLength > int64(limit) {
		return nil, routeLarge
	}
	kind, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil || kind != "application/json" || res.Header.Get("Content-Encoding") != "" {
		return nil, routeInvalid
	}
	body := &io.LimitedReader{R: res.Body, N: int64(limit) + 1}
	if s.library != "" {
		data, result := loadLibrary(r.Context(), body, s.library, s.secrets)
		if body.N == 0 {
			return nil, routeLarge
		}
		return data, result
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return nil, requestFailure(err)
	}
	if body.N == 0 {
		return nil, routeLarge
	}
	var projected []byte
	var ok bool
	if paged {
		projected, ok = projectImportPage(data, r.Header, s.secrets)
	} else {
		projected, ok = project(data, s.bridge, s.secrets)
	}
	if !ok {
		return nil, routeInvalid
	}
	return projected, routeOK
}
