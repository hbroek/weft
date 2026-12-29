// Package web serves the per-user HTML pages, RSS feeds and the REST API.
package web

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hbroek/weft/internal/fetch"
	"github.com/hbroek/weft/internal/oauth"
	"github.com/hbroek/weft/internal/store"
)

// Config controls how hosts map to users.
type Config struct {
	// Host, when set, makes this a server for one account at exactly this host name (weft serve -host): the account
	// HostUser has it as its address with no DNS proof or daily checks, and its owner cannot change it. BaseDomain is
	// then the host itself, so no name.<BaseDomain> address exists.
	Host, HostUser string
	// BaseDomain is the hosted domain: name.<BaseDomain> serves user "name".
	BaseDomain string
	// Scheme is "http" or "https", used in absolute URLs.
	Scheme string
	// Port, such as ":8080", is added to the addresses the server makes without a request to read the host from (the
	// Webmentions it sends again for a removed account). Empty for the standard port.
	Port string
	// AllowPrivate lets the server fetch feeds from loopback and private addresses.
	// Needed for local development and tests; leave off when hosting.
	AllowPrivate bool
	// Verbose logs every API call (and inbound Webmention) with its status and timing.
	Verbose bool
	// CNAMETarget is the host name users point a custom domain's CNAME record at; shown on the profile
	// page. Empty when the instance has no single name for it.
	CNAMETarget string
	// LookupTXT and LookupCNAME read DNS when a custom domain is verified. Nil means the system resolver;
	// tests replace them.
	LookupTXT   func(ctx context.Context, name string) ([]string, error)
	LookupCNAME func(ctx context.Context, name string) (string, error)
	// ReachDomain fetches /.well-known/weft-domain from a custom domain, to see that requests to it arrive
	// here. Nil means a real request; tests replace it.
	ReachDomain func(ctx context.Context, domain string) (string, error)
	// TrustProxy takes the caller's address from X-Forwarded-For, which the reverse proxy in front of the server
	// appends. Set it only behind one: otherwise anyone can claim to be any address.
	TrustProxy bool
	// NoLimits turns the rate limits off, for load tests.
	NoLimits bool
	// Pictures: the largest file accepted (bytes), the most pixels in one, the longest side of a "compact"
	// picture, and how much each user may store in all (bytes; negative for no limit). Zero means the default
	// (5 MB, 24 million, 1600 pixels, 200 MB). A server tells itself apart from others by what it offers here.
	// MaxUploadBytes is the largest file accepted at the Compact size, which is made smaller before it is kept.
	MaxImageBytes, MaxUploadBytes, MaxImagePixels, CompactSide int
	MediaQuota                                                 int64
	// SiteDir is a folder of static files (the landing page) served at www.<BaseDomain>. Empty serves nothing there.
	SiteDir string
	// MaxUsers is the number of accounts the landing page says there are places for (0: it names no number).
	MaxUsers int
	// Signups turns on the self-service sign-up at www.<BaseDomain>/signup: a person who controls weft.<their domain>
	// makes an account without the operator. Off unless asked for.
	Signups bool
	// OAuth lets apps that a user approves act for them through the API, with the user's own sign-in, and not only with
	// the account's API token. Off unless the operator asks for it: with it off there are no /oauth pages, no
	// discovery documents, and the API accepts only the account's own token, even where an OAuth token was issued before.
	OAuth bool
	// ActivityPub lets an account that switches it on on its profile page be found from the fediverse: WebFinger, the actor
	// and NodeInfo. It is off unless the operator asks for it, and then off for each account until the account says so.
	ActivityPub bool
	// Crosspost lets an account send copies of its posts to Bluesky (set up on its profile page).
	Crosspost bool
	// ThreadsHosts are the hosts whose accounts may send copies to Threads. Threads crossposting is still in progress:
	// until it is finished (a "Connect Threads" button, and Meta's review for other people's accounts) it is open to
	// these hosts only, and hidden everywhere else.
	ThreadsHosts []string
	// Admin turns on the administration pages for the accounts marked as administrators (weft user admin). They are
	// served on the private listener (-internal) and, with AdminPublic, also at admin.<BaseDomain> on the public
	// one, which should then be behind something that checks who asks (Cloudflare Access, a VPN).
	Admin, AdminPublic bool
	// Mail sends a message to an address, for the warnings an account's owner should get. Nil means there is no
	// connector, and nothing is sent: the warnings are on the owner's pages. The addresses come from the accounts;
	// an account without one is not mailed.
	Mail func(ctx context.Context, to, subject, body string) error
}

type Server struct {
	cfg Config
	st  *store.Instance

	apBackoff   []time.Duration // the waits between tries of an ActivityPub delivery; nil means the usual ones (tests set it)
	apWG        sync.WaitGroup  // lookups of replies and likes that go on after the request that made them
	oauthPruned time.Time       // when OAuth data was last pruned; used only by the poller's goroutine
	mux         *http.ServeMux
	web         *fetch.Client
	threadsBase string // the Threads API, when it is not Meta's (tests)
	finalsMu    sync.Mutex
	finals      map[string]finalEntry // where a liked address ends up after its redirects, kept for an hour
	// wake nudges the background worker after a Webmention job is queued.
	wake chan struct{}
	// adj holds the user's own likes and unlikes not yet in the authors' published counts.
	adjMu sync.Mutex
	adj   map[adjKey]likeAdj
	// lim holds the rate limits; nil when they are off.
	lim *limits
	// scaled keeps recent smaller copies of large pictures.
	scaled *scaleCache
	// items keeps recently fetched posts for the thread page.
	items *itemCache
	// pulls are the moves of accounts to this server that are running or just ended.
	pulls pullSet
	// checking is set while the daily check of the bound domains runs, so that a slow one is not started twice.
	checking atomic.Bool
}

func New(cfg Config, st *store.Instance) *Server {
	if cfg.Scheme == "" {
		cfg.Scheme = "http"
	}
	s := &Server{cfg: cfg, st: st, mux: http.NewServeMux(), web: fetch.New(cfg.AllowPrivate), wake: make(chan struct{}, 1), scaled: newScaleCache(scaleMemory), items: newItemCache(itemTTL, itemEntries)}
	if !cfg.NoLimits && !limitsOffInTests {
		s.lim = newLimits()
	}
	// public pages
	s.mux.Handle("GET /static/", s.staticHandler())
	s.mux.Handle("GET /favicon.ico", s.staticHandler())
	s.mux.HandleFunc("GET /{$}", s.user(s.home))
	s.mux.HandleFunc("GET /feed.xml", s.user(s.feed))
	s.mux.HandleFunc("GET /posts/{slug}", s.user(s.permalink))
	s.mux.HandleFunc("GET /media/{name}", s.user(s.mediaGet))
	s.mux.HandleFunc("POST /media", s.user(s.mediaUpload))
	s.mux.HandleFunc("POST /media/keep", s.user(s.mediaKeep))
	s.mux.HandleFunc("GET /images", s.user(s.imagesPage))
	s.mux.HandleFunc("POST /images/delete", s.user(s.imageDelete))
	s.mux.HandleFunc("POST /profile/avatar", s.user(s.avatarUpload))
	s.mux.HandleFunc("POST /profile/avatar/remove", s.user(s.avatarRemove))
	// human UI (session cookie)
	s.mux.HandleFunc("GET /login", s.user(s.loginForm))
	s.mux.HandleFunc("POST /login", s.user(s.login))
	s.mux.HandleFunc("POST /logout", s.user(s.logout))
	s.mux.HandleFunc("GET /compose", s.user(s.composeForm))
	s.mux.HandleFunc("POST /compose", s.user(s.compose))
	s.mux.HandleFunc("POST /preview", s.user(s.preview))
	s.mux.HandleFunc("GET /posts/{slug}/edit", s.user(s.editForm))
	s.mux.HandleFunc("POST /posts/{slug}/edit", s.user(s.edit))
	s.mux.HandleFunc("POST /posts/{slug}/delete", s.user(s.deleteForm))
	s.mux.HandleFunc("POST /posts/{slug}/send/{network}", s.user(s.sendNowForm))
	s.mux.HandleFunc("POST /posts/{slug}/check/threads", s.user(s.checkNowForm))
	s.mux.HandleFunc("GET /unpublished", s.user(s.unpublishedList))
	s.mux.HandleFunc("GET /posts/{slug}/publish", s.user(s.publishForm))
	s.mux.HandleFunc("POST /posts/{slug}/publish", s.user(s.publish))
	s.mux.HandleFunc("POST /webmention", s.user(s.webmention))
	s.mux.HandleFunc("GET /thread", s.user(s.thread))
	s.mux.HandleFunc("GET /likes.xml", s.user(s.likesFeed))
	s.mux.HandleFunc("GET /likes/{id}", s.user(s.likePage))
	s.mux.HandleFunc("POST /like", s.user(s.likeForm))
	s.mux.HandleFunc("POST /unlike", s.user(s.unlikeForm))
	s.mux.HandleFunc("GET /posts/{slug}/replies.xml", s.user(s.repliesFeed))
	s.mux.HandleFunc("GET /posts/{slug}/likes.xml", s.user(s.postLikesFeed))
	s.mux.HandleFunc("GET /replies", s.user(s.moderation))
	s.mux.HandleFunc("POST /replies/{id}/status", s.user(s.moderateForm))
	s.mux.HandleFunc("GET /following.opml", s.user(s.opml))
	s.mux.HandleFunc("GET /timeline", s.user(s.timeline))
	s.mux.HandleFunc("GET /liked-by", s.user(s.likedByPage))
	s.mux.HandleFunc("GET /profile", s.user(s.profileForm))
	s.mux.HandleFunc("POST /profile", s.user(s.profile))
	s.mux.HandleFunc("POST /profile/apps/revoke", s.user(s.appRevoke))
	s.mux.HandleFunc("POST /export", s.user(s.export))
	s.mux.HandleFunc("GET /password", s.user(s.passwordForm))
	s.mux.HandleFunc("POST /password", s.user(s.password))
	s.mux.HandleFunc("GET /.well-known/webfinger", s.user(s.webfinger))
	s.mux.HandleFunc("GET /.well-known/nodeinfo", s.user(s.nodeInfoLinks))
	s.mux.HandleFunc("GET /nodeinfo/2.1", s.user(s.nodeInfo))
	s.mux.HandleFunc("GET /outbox", s.user(s.outbox))
	s.mux.HandleFunc("POST /inbox", s.user(s.inbox))
	s.mux.HandleFunc("GET /followers", s.user(s.collection("followers", func(q *req) int { return q.sp.APFollowerCount(q.host.ID) })))
	s.mux.HandleFunc("POST /profile/activitypub", s.user(s.apSwitch))
	s.mux.HandleFunc("POST /profile/bluesky", s.user(s.xpSave))
	s.mux.HandleFunc("POST /profile/bluesky/remove", s.user(s.xpRemove))
	s.mux.HandleFunc("POST /profile/threads", s.user(s.xtSave))
	s.mux.HandleFunc("POST /profile/threads/remove", s.user(s.xtRemove))
	s.mux.HandleFunc("POST /profile/activitypub/handle", s.user(s.apHandle))
	s.mux.HandleFunc("POST /profile/activitypub/move", s.user(s.apMove))
	s.mux.HandleFunc("GET /search", s.user(s.search))
	s.mux.HandleFunc("GET /.well-known/bonbon.json", s.user(s.bonbon))
	s.mux.HandleFunc("GET /.well-known/weft-domain", s.user(s.domainProof))
	s.mux.HandleFunc("POST /domain", s.user(s.domainSet))
	s.mux.HandleFunc("POST /domain/check", s.user(s.domainCheck))
	s.mux.HandleFunc("POST /domain/remove", s.user(s.domainRemove))
	s.mux.HandleFunc("POST /move/code", s.user(s.moveCode))
	s.mux.HandleFunc("POST /move/cancel", s.user(s.moveCancel))
	s.mux.HandleFunc("POST /move/finish", s.user(s.moveFinish))
	s.mux.HandleFunc("POST /move/receive", s.user(s.moveReceive))
	s.mux.HandleFunc("GET /move/status", s.user(s.moveStatus))
	s.mux.HandleFunc("POST "+movePath+"{step}", s.user(s.moveStep))
	s.mux.HandleFunc("GET "+movePath+"data", s.user(s.moveData))
	s.mux.HandleFunc("GET /.well-known/oauth-authorization-server", s.oauthOnly(s.authServerMeta))
	s.mux.HandleFunc("GET /.well-known/oauth-protected-resource", s.oauthOnly(s.protectedResourceMeta))
	s.mux.HandleFunc("POST /oauth/register", s.oauthOnly(s.registerClient))
	s.mux.HandleFunc("OPTIONS /oauth/register", s.oauthOnly(s.oauthPreflight))
	s.mux.HandleFunc("OPTIONS /.well-known/oauth-authorization-server", s.oauthOnly(s.oauthPreflight))
	s.mux.HandleFunc("OPTIONS /.well-known/oauth-protected-resource", s.oauthOnly(s.oauthPreflight))
	s.mux.HandleFunc("POST /oauth/token", s.oauthOnly(s.token))
	s.mux.HandleFunc("POST /oauth/revoke", s.oauthOnly(s.revoke))
	s.mux.HandleFunc("OPTIONS /oauth/token", s.oauthOnly(s.oauthPreflight))
	s.mux.HandleFunc("OPTIONS /oauth/revoke", s.oauthOnly(s.oauthPreflight))
	s.mux.HandleFunc("GET /oauth/logo/{id}", s.oauthOnly(s.logo))
	s.mux.HandleFunc("GET /oauth/authorize", s.oauthUser(s.authorize))
	s.mux.HandleFunc("POST /oauth/authorize", s.oauthUser(s.authorizeAnswer))
	// REST API: with the account's own token, or an OAuth token that has the scope named here
	for _, a := range apiRoutes(s) {
		s.api(a.scope, a.route, a.h)
	}
	s.mux.HandleFunc("GET /following", s.user(s.followingPage))
	s.mux.HandleFunc("POST /following", s.user(s.followForm))
	s.mux.HandleFunc("POST /following/remove", s.user(s.unfollowForm))
	s.mux.HandleFunc("POST /following/refresh", s.user(s.refreshForm))
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !s.admit(w, r) {
		return
	}
	w, done := withGzip(w, r)
	defer done()
	if s.cfg.Admin && s.cfg.AdminPublic {
		if h, _ := splitHost(r.Host); h == "admin."+s.cfg.BaseDomain {
			s.adminMux().ServeHTTP(w, r)
			return
		}
	}
	if s.cfg.SiteDir != "" || s.cfg.Signups {
		h, _ := splitHost(r.Host)
		if h == "www."+s.cfg.BaseDomain {
			s.landing(w, r)
			return
		}
		if h == s.cfg.BaseDomain { // the bare domain is not an account: send it to the landing page
			http.Redirect(w, r, s.cfg.Scheme+"://www."+s.cfg.BaseDomain+s.cfg.Port+r.URL.RequestURI(), http.StatusMovedPermanently)
			return
		}
	}
	if s.lim != nil && strings.HasPrefix(r.URL.Path, "/api/") { // a wrong token counts against the caller
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		s.serve(sw, r)
		if sw.status == http.StatusUnauthorized {
			s.lim.badToken.take(s.clientIP(r))
		}
		return
	}
	s.serve(w, r)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Verbose && (strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/webmention") {
		s.logged(w, r)
		return
	}
	if s.cfg.Verbose && (r.Method == http.MethodPost || !strings.HasPrefix(r.URL.Path, "/static/")) {
		s.loggedForm(w, r) // every page request but the static files: it is how a redirect is traced
		return
	}
	s.mux.ServeHTTP(w, r)
}

type statusWriter struct {
	http.ResponseWriter
	status   int
	location string
}

// Unwrap lets http.ResponseController reach the real writer, to change a deadline.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusWriter) WriteHeader(c int) {
	w.status = c
	w.location = w.Header().Get("Location")
	w.ResponseWriter.WriteHeader(c)
}

// loggedForm serves a page request or form post and logs one line: host, method, path, status, where it
// redirected to and the page it came from. The query and the body are not logged: they can hold a password.
func (s *Server) loggedForm(w http.ResponseWriter, r *http.Request) {
	sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
	s.mux.ServeHTTP(sw, r)
	line := fmt.Sprintf("form %s %s %s -> %d", r.Host, r.Method, r.URL.Path, sw.status)
	if sw.location != "" {
		line += " " + sw.location
	}
	if ref := r.Header.Get("Referer"); ref != "" {
		line += " (from " + ref + ")"
	} else {
		line += " (no Referer)"
	}
	log.Print(line)
}

// logged serves r and logs one line: host, method, path, request body (cut short), status, time.
// Tokens travel in the Authorization header, which is never logged.
func (s *Server) logged(w http.ResponseWriter, r *http.Request) {
	var body string
	if r.Body != nil && r.Method != http.MethodGet {
		b, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		r.Body = io.NopCloser(bytes.NewReader(b))
		body = strings.Join(strings.Fields(string(b)), " ")
		if rs := []rune(body); len(rs) > 200 {
			body = string(rs[:200]) + "…"
		}
	}
	sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
	start := time.Now()
	s.mux.ServeHTTP(sw, r)
	line := fmt.Sprintf("api %s %s %s -> %d (%s)", r.Host, r.Method, r.URL.RequestURI(), sw.status, time.Since(start).Round(time.Millisecond))
	if body != "" {
		line += " " + body
	}
	log.Print(line)
}

// splitHost separates a Host header into the lowercase host name and the ":port" suffix ("" if none).
func splitHost(host string) (name, port string) {
	if i := strings.LastIndex(host, ":"); i >= 0 && !strings.Contains(host[i:], "]") {
		return strings.ToLower(host[:i]), host[i:]
	}
	return strings.ToLower(host), ""
}

// hostUser extracts the user name from the Host header, or "" if it is not a user host: either
// name.<BaseDomain>, or the verified custom domain of a user.
func (s *Server) hostUser(host string) string {
	h, _ := splitHost(host)
	if suffix := "." + s.cfg.BaseDomain; strings.HasSuffix(h, suffix) {
		return strings.TrimSuffix(h, suffix)
	}
	if name, ok := s.st.HostUser(h); ok {
		return name
	}
	return ""
}

// originOf is the origin a user is served at: their verified custom domain, or name.<BaseDomain>. The port
// of the request is kept, which only matters where the server is reached on one (development).
func (s *Server) originOf(name string, r *http.Request) string {
	_, port := splitHost(r.Host)
	if d := s.st.Dir(name).Domain; d != "" {
		return s.cfg.Scheme + "://" + d + port
	}
	return s.cfg.Scheme + "://" + name + "." + s.cfg.BaseDomain + port
}

// redirectCache is how long a browser may keep a redirect to a user's current address before it asks
// again. The status says "permanent", which browsers otherwise keep for ever; an hour lets a mistake,
// or a removed custom domain, be undone.
const redirectCache = "max-age=3600"

// domainRedirectCache is the same for the redirect from the instance's address to a custom domain, kept short
// because that is the redirect that goes wrong: a domain whose DNS or certificate stops working strands anyone
// whose browser remembers it, and five minutes is how long that lasts.
const domainRedirectCache = "max-age=300"

// moveRedirect sends a request to the same place at the origin to, with a permanent redirect: 301 for
// GET and HEAD, which is the one every feed reader and old browser understands as "update your
// address", and 308 for other methods, the only permanent redirect that keeps the method and the body.
func moveRedirect(w http.ResponseWriter, r *http.Request, to, cache string) {
	code := http.StatusMovedPermanently
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		code = http.StatusPermanentRedirect
	}
	w.Header().Set("Cache-Control", cache)
	http.Redirect(w, r, to+r.URL.RequestURI(), code)
}

// route sends a request that is not for the user's current address — the old address of a user who
// moved to another server, or the instance's address of one who has a verified custom domain — to
// the current one, and reports false. Everything is redirected, the feed too: a feed reader that
// sees a permanent redirect knows the feed moved.
func (s *Server) route(w http.ResponseWriter, r *http.Request, name string) bool {
	e := s.st.Dir(name)
	if e.Status == store.StatusSuspended || e.Status == store.StatusRemoved {
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "This account is not available.", http.StatusGone)
		return false
	}
	if e.Status == store.StatusMoved {
		moveRedirect(w, r, e.MovedTo, redirectCache)
		return false
	}
	if h, port := splitHost(r.Host); e.Domain != "" && h != e.Domain && !keepsOldAddress(r.URL.Path) {
		moveRedirect(w, r, s.cfg.Scheme+"://"+e.Domain+port, domainRedirectCache)
		return false
	}
	return true
}

// keepsOldAddress is true for the owner's own pages for signing in and managing the address. They are never
// redirected to a custom domain: if the domain stops reaching this server (its DNS changed, a certificate
// failed), the owner can still sign in at the instance's address and remove it, instead of being sent after it.
func keepsOldAddress(path string) bool {
	switch path {
	case "/login", "/logout", "/password", "/profile", "/domain", "/domain/check", "/domain/remove":
		return true
	}
	return false
}

func (s *Server) base(r *http.Request) string { return s.cfg.Scheme + "://" + r.Host }

// postURL is a post's permanent address: the author's host plus the post's slug.
func (s *Server) postURL(r *http.Request, id int64) string {
	slug, err := reqOf(r).sp.SlugByID(id)
	if err != nil {
		return s.base(r) + "/posts/"
	}
	return s.base(r) + "/posts/" + slug
}

type ctxKey struct{}

// reqOf returns the request context that user() attached: the host user and visitor.
func reqOf(r *http.Request) *req { return r.Context().Value(ctxKey{}).(*req) }

// req carries what handlers need about the request's host user and visitor.
type req struct {
	host  *store.User
	sp    *store.Space // the host user's data
	owner bool         // visitor is logged in as the host user
	need  string       // an API call: the OAuth scope a token must have for this route
}

func (s *Server) user(h func(http.ResponseWriter, *http.Request, *req)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := s.hostUser(r.Host)
		if name == "" {
			http.NotFound(w, r)
			return
		}
		if !s.route(w, r, name) {
			return
		}
		if s.refusesChanges(name, r) {
			w.Header().Set("Retry-After", "60")
			http.Error(w, "This account is being moved to another server and cannot be changed now.", http.StatusServiceUnavailable)
			return
		}
		sp, release, err := s.st.Space(name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer release()
		u, err := sp.User()
		if err != nil {
			http.NotFound(w, r)
			return
		}
		q := &req{host: u, sp: sp}
		if c, err := r.Cookie(cookieName); err == nil {
			if su, err := sp.UserBySession(c.Value); err == nil && su.ID == u.ID {
				q.owner = true
			}
		}
		if q.owner && !openWithTemporaryPassword(r.URL.Path) && sp.MustChangePassword() {
			http.Redirect(w, r, "/password", http.StatusSeeOther)
			return
		}
		if r.Method == http.MethodPost && !strings.HasPrefix(r.URL.Path, "/api/") && !sameOrigin(r) {
			http.Error(w, "cross-origin request refused", http.StatusForbidden)
			return
		}
		h(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, q)), q)
	}
}

// sameOrigin refuses form posts that a browser reports as coming from another origin.
func sameOrigin(r *http.Request) bool {
	for _, h := range []string{"Origin", "Referer"} {
		if v := r.Header.Get(h); v != "" {
			u, err := url.Parse(v)
			return err == nil && u.Host == r.Host
		}
	}
	return true
}

// bearer checks the token of an API call against the host's user: the account's own token, which may do anything, or
// (with -oauth) an OAuth access token, which may do what its scope says for the route (q.need).
func (s *Server) bearer(r *http.Request, q *req) error {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return errMissingToken
	}
	if strings.HasPrefix(tok, oauth.PrefixAccess) { // not an account token, which is plain hex
		if !s.cfg.OAuth {
			return errBadToken
		}
		a, err := s.st.OAuthAccess(tok)
		if err != nil || a.User != q.host.Name {
			return errBadToken
		}
		if q.need == "" || !oauth.HasScope(a.Scope, q.need) { // a route with no scope named is closed to apps
			return &scopeError{q.need}
		}
		return nil
	}
	u, err := q.sp.UserByToken(tok)
	if err != nil || u.ID != q.host.ID {
		return errBadToken
	}
	return nil
}

var (
	errMissingToken = errors.New("missing bearer token")
	errBadToken     = errors.New("invalid token for this host")
)

// scopeError is a valid OAuth token that is not allowed to do this.
type scopeError struct{ need string }

func (e *scopeError) Error() string { return "this token does not have the " + e.need + " scope" }

// denied answers an API call whose token was refused: 401 for a missing or wrong one, 403 for one that lacks the
// scope. With OAuth on, the answer says where to find the server that issues tokens (RFC 9728, RFC 6750).
func (s *Server) denied(w http.ResponseWriter, r *http.Request, q *req, err error) {
	status, h := http.StatusUnauthorized, "Bearer"
	if s.cfg.OAuth {
		h += ` resource_metadata="` + s.originOf(q.host.Name, r) + `/.well-known/oauth-protected-resource"`
		var se *scopeError
		switch {
		case errors.As(err, &se):
			status = http.StatusForbidden
			h += ` error="insufficient_scope"`
			if se.need != "" {
				h += ` scope="` + se.need + `"`
			}
		case err == errBadToken:
			h += ` error="invalid_token"`
		}
	}
	w.Header().Set("WWW-Authenticate", h)
	http.Error(w, err.Error(), status)
}

// api serves an address of the REST API to a token that has scope.
func (s *Server) api(scope, route string, h func(http.ResponseWriter, *http.Request, *req)) {
	if scope == "" {
		panic("API route " + route + " has no scope")
	}
	s.mux.HandleFunc(route, s.user(func(w http.ResponseWriter, r *http.Request, q *req) {
		q.need = scope
		h(w, r, q)
	}))
}
