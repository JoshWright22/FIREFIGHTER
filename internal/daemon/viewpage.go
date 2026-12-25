package daemon

// The view page: a local web page that draws the history (history.go) and status. It is served on
// 127.0.0.1 only, read-only, behind a key derived from the guard's token (a browser can't send the
// token header), and it holds no scripts or fonts from anywhere else.

import (
	"crypto/hmac"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"net/http"
	"strconv"
	"time"
)

//go:embed viewpage.html
var viewPage []byte

// ViewKey is the page's key for a guard with this token: it reads status and history, nothing else.
func ViewKey(token string) string {
	m := hmac.New(sha256.New, []byte(token))
	m.Write([]byte("firefighter view"))
	return hex.EncodeToString(m.Sum(nil))[:32]
}

// ViewData is what the page polls: status now, and history from a minute on.
type ViewData struct {
	Status  Status   `json:"status"`
	History []Sample `json:"history"`
}

func pageHeaders(w http.ResponseWriter) {
	w.Header().Set("Referrer-Policy", "no-referrer") // the key is in the URL
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
}

func (d *Daemon) viewHTML(w http.ResponseWriter, r *http.Request) {
	pageHeaders(w)
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; img-src data:")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(viewPage)
}

func (d *Daemon) viewData(w http.ResponseWriter, r *http.Request) {
	pageHeaders(w)
	since := time.Now().Add(-historyKeep * time.Minute)
	if m, err := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64); err == nil && m > since.Unix()/60 {
		since = time.Unix(m*60, 0)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	reply(w, ViewData{Status: d.status(), History: d.historySince(since)})
}

// viewAllowed: a GET of the page or its data with the right key.
func (d *Daemon) viewAllowed(r *http.Request) bool {
	if r.Method != http.MethodGet || (r.URL.Path != "/view" && r.URL.Path != "/view/data") || d.Token == "" {
		return false
	}
	return hmac.Equal([]byte(r.URL.Query().Get("k")), []byte(ViewKey(d.Token)))
}
