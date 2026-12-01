package api

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"time"
)

var (
	desktopBaseTagPattern  = regexp.MustCompile(`(?i)<base\b[^>]*>`)
	desktopRootURLPattern  = regexp.MustCompile(`(?i)(src|href|action)=(['"])/([^'"/][^'"]*)`)
	desktopAssetURLPattern = regexp.MustCompile(`(?i)(src|href|action)=(['"])(?:\./)?(assets/[^'"]*)`)
	desktopCSSURLPattern   = regexp.MustCompile(`(?i)url\(\s*(['"]?)([^)'"\s]+)['"]?\s*\)`)
)

type desktopSession struct {
	upstream string
	password string
}

type desktopTicket struct {
	deviceID string
	expires  time.Time
}

func (s *Server) handleOpenDeviceDesktop(w http.ResponseWriter, r *http.Request) {
	ctx := authFrom(r)
	deviceID := r.PathValue("id")
	dev, ok := s.deviceByIDForRequest(r, ctx.UserID, deviceID)
	if !ok && ctx.Admin {
		if all, err := s.store.ListAllDevices(); err == nil {
			for _, candidate := range all {
				if candidate.ID == deviceID {
					dev, ok = candidate, true
					break
				}
			}
		}
	}
	if !ok {
		writeErr(w, http.StatusNotFound, "device not found")
		return
	}
	if dev.Kind != "cloud" {
		writeErr(w, http.StatusBadRequest, "Web 远程桌面目前只支持云端设备")
		return
	}
	provider, ok := s.prov.(interface {
		StartRemoteDesktop(ctx context.Context, workerID string) (string, string, error)
	})
	if !ok || !s.prov.Enabled() {
		writeErr(w, http.StatusNotImplemented, "当前设备供应方式未配置 Web 远程桌面")
		return
	}
	upstream, password, err := provider.StartRemoteDesktop(r.Context(), dev.WorkerID)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	ticketBytes := make([]byte, 32)
	if _, err := rand.Read(ticketBytes); err != nil {
		writeErr(w, http.StatusInternalServerError, "failed to create desktop ticket")
		return
	}
	ticket := hex.EncodeToString(ticketBytes)
	basePath := "/v1/devices/" + url.PathEscape(deviceID) + "/desktop/proxy/"
	expires := time.Now().Add(2 * time.Hour)
	s.desktopMu.Lock()
	s.desktops[deviceID] = desktopSession{upstream: upstream, password: password}
	s.desktopTickets[ticket] = desktopTicket{deviceID: deviceID, expires: expires}
	for key, entry := range s.desktopTickets {
		if time.Now().After(entry.expires) {
			delete(s.desktopTickets, key)
		}
	}
	s.desktopMu.Unlock()
	http.SetCookie(w, &http.Cookie{
		Name: desktopCookieName(deviceID), Value: ticket, Path: "/",
		Expires: expires, HttpOnly: true,
		Secure:   r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"),
		SameSite: http.SameSiteStrictMode,
	})
	w.Header().Set("Cache-Control", "no-store")
	webBase := ""
	if s.auth != nil {
		webBase = strings.TrimRight(s.auth.Config().WebBaseURL, "/")
	}
	writeJSON(w, http.StatusOK, map[string]string{"url": webBase + basePath + "index.html?autoconnect=true&ticket=" + ticket})
}

func (s *Server) handleCloseDeviceDesktop(w http.ResponseWriter, r *http.Request) {
	ctx := authFrom(r)
	deviceID := r.PathValue("id")
	dev, ok := s.deviceByIDForRequest(r, ctx.UserID, deviceID)
	if !ok {
		writeErr(w, http.StatusNotFound, "device not found")
		return
	}
	if provider, ok := s.prov.(interface {
		StopRemoteDesktop(context.Context, string) error
	}); ok {
		if err := provider.StopRemoteDesktop(r.Context(), dev.WorkerID); err != nil {
			writeErr(w, http.StatusBadGateway, err.Error())
			return
		}
	}
	s.desktopMu.Lock()
	delete(s.desktops, deviceID)
	for ticket, entry := range s.desktopTickets {
		if entry.deviceID == deviceID {
			delete(s.desktopTickets, ticket)
		}
	}
	s.desktopMu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func desktopCookieName(deviceID string) string {
	return "sounder_desktop_" + strings.ReplaceAll(deviceID, "-", "_")
}

func (s *Server) handleDeviceDesktopProxy(w http.ResponseWriter, r *http.Request) {
	deviceID := r.PathValue("id")
	ticket := r.URL.Query().Get("ticket")
	if ticket == "" {
		if cookie, err := r.Cookie(desktopCookieName(deviceID)); err == nil {
			ticket = cookie.Value
		}
	}
	s.desktopMu.Lock()
	access, ticketOK := s.desktopTickets[ticket]
	session, sessionOK := s.desktops[deviceID]
	s.desktopMu.Unlock()
	if !ticketOK || access.deviceID != deviceID || time.Now().After(access.expires) || !sessionOK {
		http.Error(w, "desktop session expired", http.StatusUnauthorized)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: desktopCookieName(deviceID), Value: ticket, Path: "/",
		Expires: access.expires, HttpOnly: true,
		Secure:   r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"),
		SameSite: http.SameSiteStrictMode,
	})
	upstream, err := url.Parse("https://" + session.upstream + ":6901")
	if err != nil {
		http.Error(w, "invalid desktop upstream", http.StatusBadGateway)
		return
	}
	prefix := "/v1/devices/" + url.PathEscape(deviceID) + "/desktop/proxy/"
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	proxy.Transport = &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	director := proxy.Director
	proxy.Director = func(req *http.Request) {
		director(req)
		upstreamPath := strings.TrimPrefix(r.URL.Path, prefix)
		for strings.HasPrefix(upstreamPath, prefix) {
			upstreamPath = strings.TrimPrefix(upstreamPath, prefix)
		}
		req.URL.Path = "/" + strings.TrimLeft(upstreamPath, "/")
		req.URL.RawPath = ""
		query := req.URL.Query()
		query.Del("ticket")
		req.URL.RawQuery = query.Encode()
		req.Header.Del("Accept-Encoding")
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("kasm_user:"+session.password)))
		req.Header.Set("X-Forwarded-Prefix", strings.TrimSuffix(prefix, "/"))
	}
	proxy.ModifyResponse = func(resp *http.Response) error {
		resp.Header.Del("X-Frame-Options")
		resp.Header.Del("Content-Security-Policy")
		if loc := resp.Header.Get("Location"); strings.HasPrefix(loc, "/") {
			resp.Header.Set("Location", strings.TrimSuffix(prefix, "/")+loc)
		}
		if strings.Contains(resp.Header.Get("Content-Type"), "text/css") {
			body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
			if err != nil {
				return err
			}
			_ = resp.Body.Close()
			css := desktopCSSURLPattern.ReplaceAllStringFunc(string(body), func(match string) string {
				parts := desktopCSSURLPattern.FindStringSubmatch(match)
				resource := parts[2]
				if strings.HasPrefix(resource, "data:") || strings.HasPrefix(resource, "#") || strings.HasPrefix(resource, "//") {
					return match
				}
				parsed, err := url.Parse(resource)
				if err != nil || parsed.IsAbs() {
					return match
				}
				resolved := (&url.URL{Path: r.URL.Path}).ResolveReference(parsed)
				if !strings.HasPrefix(resolved.Path, prefix) {
					resolved.Path = prefix + strings.TrimLeft(resolved.Path, "/")
				}
				query := resolved.Query()
				query.Set("ticket", ticket)
				resolved.RawQuery = query.Encode()
				return `url("` + resolved.RequestURI() + `")`
			})
			resp.Body = io.NopCloser(strings.NewReader(css))
			resp.ContentLength = int64(len(css))
			resp.Header.Set("Content-Length", fmt.Sprint(len(css)))
			return nil
		}
		if !strings.Contains(resp.Header.Get("Content-Type"), "text/html") {
			return nil
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		html := string(body)
		// Kasm emits relative ./assets URLs. Avoid injecting <base>: the Kasm
		// response can already be mounted at X-Forwarded-Prefix, which would
		// duplicate the proxy path and leave those requests without a ticket.
		html = desktopBaseTagPattern.ReplaceAllString(html, "")
		rewriteResource := func(pattern *regexp.Regexp, value func([]string) string) string {
			return pattern.ReplaceAllStringFunc(html, func(attribute string) string {
				return value(pattern.FindStringSubmatch(attribute))
			})
		}
		withTicket := func(resource string) string {
			resourceURL, err := url.Parse(resource)
			if err != nil {
				return resource
			}
			query := resourceURL.Query()
			query.Set("ticket", ticket)
			resourceURL.RawQuery = query.Encode()
			return resourceURL.String()
		}
		proxyResource := func(path string) string {
			path = "/" + strings.TrimLeft(path, "/")
			if strings.HasPrefix(path, prefix) {
				return path
			}
			return prefix + strings.TrimPrefix(path, "/")
		}
		html = rewriteResource(desktopAssetURLPattern, func(parts []string) string {
			return parts[1] + "=" + parts[2] + withTicket(proxyResource(parts[3]))
		})
		html = rewriteResource(desktopRootURLPattern, func(parts []string) string {
			return parts[1] + "=" + parts[2] + withTicket(proxyResource(parts[3]))
		})
		// Kasm uses the same VNC_PW for its HTTP Basic gate and RFB auth. Keep
		// that password out of the URL while making it available to noVNC's
		// normal password query-parameter lookup during autoconnect.
		shim := fmt.Sprintf(`<script>(function(){const p=%q,t=%q,pw=%q,W=window.WebSocket,g=URLSearchParams.prototype.get;URLSearchParams.prototype.get=function(k){const v=g.call(this,k);return k==="password"&&v===null?pw:v};function fix(u){u=new URL(u,location.href);const socket=u.protocol==="ws:"||u.protocol==="wss:";if(socket){u.protocol=location.protocol==="https:"?"wss:":"ws:";u.host=location.host}if(u.origin===location.origin||socket){if(!u.pathname.startsWith(p)){while(u.pathname.charAt(0)==="/")u.pathname=u.pathname.slice(1);u.pathname=p+u.pathname}u.searchParams.set("ticket",t)}return u.href}window.WebSocket=new Proxy(W,{construct(C,a){try{a[0]=fix(a[0]);if(a[1]===undefined)a[1]=["binary"]}catch(e){}return Reflect.construct(C,a)}});const f=window.fetch;window.fetch=function(i,o){try{i=fix(typeof i==="string"?i:i.url)}catch(e){}return f.call(this,i,o)}})();</script>`, prefix, ticket, session.password)
		if at := strings.Index(strings.ToLower(html), "</head>"); at >= 0 {
			html = html[:at] + shim + html[at:]
		}
		resp.Body = io.NopCloser(strings.NewReader(html))
		resp.ContentLength = int64(len(html))
		resp.Header.Set("Content-Length", fmt.Sprint(len(html)))
		return nil
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		http.Error(w, "remote desktop proxy failed", http.StatusBadGateway)
	}
	proxy.ServeHTTP(w, r)
}
