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
	"strings"
	"time"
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
	writeJSON(w, http.StatusOK, map[string]string{"url": webBase + basePath + "?ticket=" + ticket})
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
		req.URL.Path = "/" + strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, prefix), "/")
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
		if !strings.Contains(resp.Header.Get("Content-Type"), "text/html") {
			return nil
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		html := string(body)
		html = strings.Replace(html, "<head>", `<head><base href="`+prefix+`">`, 1)
		html = strings.ReplaceAll(html, `src="/`, `src="`+prefix)
		html = strings.ReplaceAll(html, `href="/`, `href="`+prefix)
		html = strings.ReplaceAll(html, `action="/`, `action="`+prefix)
		html = strings.ReplaceAll(html, `src='/`, `src='`+prefix)
		html = strings.ReplaceAll(html, `href='/`, `href='`+prefix)
		html = strings.ReplaceAll(html, `action='/`, `action='`+prefix)
		shim := fmt.Sprintf(`<script>(function(){const p=%q,t=%q,W=window.WebSocket;function fix(u){u=new URL(u,location.href);if(u.origin===location.origin&&!u.pathname.startsWith(p)){while(u.pathname.charAt(0)==="/")u.pathname=u.pathname.slice(1);u.pathname=p+u.pathname;u.searchParams.set("ticket",t)}return u.href}window.WebSocket=new Proxy(W,{construct(C,a){try{a[0]=fix(a[0])}catch(e){}return Reflect.construct(C,a)}});const f=window.fetch;window.fetch=function(i,o){try{i=fix(typeof i==="string"?i:i.url)}catch(e){}return f.call(this,i,o)}})();</script>`, prefix, ticket)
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
