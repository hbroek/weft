package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hbroek/weft/internal/store"
)

// www is a reserved name, so the folder of static files can be served there without meeting an account.
func TestLandingServedAtWWW(t *testing.T) {
	s, _ := setup(t)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "index.html"), []byte("<title>Landing</title>"), 0o644)

	if w := do(s, "GET", "www.localhost", "/", "", ""); w.Code != 404 {
		t.Fatalf("without a site folder www answers %d, want 404", w.Code)
	}
	s.cfg.SiteDir = dir
	if w := do(s, "GET", "www.localhost", "/", "", ""); w.Code != 200 || w.Body.String() != "<title>Landing</title>" {
		t.Fatalf("www = %d %q", w.Code, w.Body.String())
	}
	if w := do(s, "POST", "www.localhost", "/", "", ""); w.Code != 405 {
		t.Errorf("POST to www = %d, want 405", w.Code)
	}
	if w := do(s, "GET", "alice.localhost", "/", "", ""); w.Code != 200 || w.Body.String() == "<title>Landing</title>" {
		t.Errorf("a user's site must not be the landing page: %d", w.Code)
	}
}

func postForm(s *Server, host, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "http://"+host+path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func TestWaitingListForm(t *testing.T) {
	s, _ := setup(t)
	s.cfg.SiteDir = t.TempDir()
	s.cfg.MaxUsers = 1000

	good := url.Values{"name": {"bob"}, "contact": {"bob@example.com"}, "links": {"https://bob.example/blog"}}
	if w := postForm(s, "www.localhost", "/waitlist", good.Encode()); w.Code != 200 || !strings.Contains(w.Body.String(), "on the list") {
		t.Fatalf("a good request: %d %s", w.Code, w.Body.String())
	}
	for name, v := range map[string]url.Values{
		"the same again":  good,
		"a name in use":   {"name": {"alice"}, "contact": {"a@example.com"}, "links": {"x"}},
		"no links":        {"name": {"carol"}, "contact": {"c@example.com"}},
		"a bad address":   {"name": {"carol"}, "contact": {"not an address"}, "links": {"x"}},
		"a reserved name": {"name": {"admin"}, "contact": {"d@example.com"}, "links": {"x"}},
		"an address list": {"name": {"dave"}, "contact": {"a@example.com, b@example.com"}, "links": {"x"}},
	} {
		if w := postForm(s, "www.localhost", "/waitlist", v.Encode()); w.Code != 400 {
			t.Errorf("%s: %d, want 400", name, w.Code)
		}
	}
	// a program that fills the hidden field is told thanks and nothing is kept
	bot := url.Values{"name": {"spam"}, "contact": {"s@example.com"}, "links": {"x"}, "website": {"http://spam.example"}}
	if w := postForm(s, "www.localhost", "/waitlist", bot.Encode()); w.Code != 200 {
		t.Errorf("bot: %d", w.Code)
	}
	list, _ := s.st.Waitlist()
	if len(list) != 1 || list[0].Name != "bob" {
		t.Fatalf("the list holds %+v", list)
	}

	w := do(s, "GET", "www.localhost", "/status.json", "", "")
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got["accounts"] != 1.0 || got["waiting"] != 1.0 || got["cap"] != 1000.0 || got["signups"] != false {
		t.Errorf("status = %s (%v)", w.Body.String(), err)
	}
	// only the landing host takes the form
	if w := postForm(s, "alice.localhost", "/waitlist", good.Encode()); w.Code == 200 && strings.Contains(w.Body.String(), "on the list") {
		t.Error("a user's site took a waiting list request")
	}
}

// A sign-up with a domain, from the form to the account.
func TestSignupWithADomain(t *testing.T) {
	s, _ := setup(t)
	s.cfg.CNAMETarget = "custom.localhost"
	s.cfg.MaxUsers = 5
	txt := map[string][]string{}
	s.cfg.LookupTXT = func(_ context.Context, name string) ([]string, error) { return txt[name], nil }
	s.cfg.LookupCNAME = func(context.Context, string) (string, error) { return "", errors.New("no CNAME") }

	// off by default
	for _, p := range []string{"/signup", "/signup/check", "/signup/finish"} {
		if w := do(s, "GET", "www.localhost", p, "", ""); w.Code != 404 {
			t.Fatalf("%s with sign-ups off: %d, want 404", p, w.Code)
		}
	}
	s.cfg.Signups = true
	if w := do(s, "GET", "www.localhost", "/signup", "", ""); w.Code != 200 || !strings.Contains(w.Body.String(), "weft.example.com") {
		t.Fatalf("the form: %d", w.Code)
	}

	start := func(domain, name string) *httptest.ResponseRecorder {
		return postForm(s, "www.localhost", "/signup", url.Values{"domain": {domain}, "name": {name}, "email": {"bob@example.org"}}.Encode())
	}
	for name, c := range map[string][2]string{
		"a name further down":   {"weft.blog.example.com", "bob"},
		"the wrong first label": {"www.example.com", "bob"},
		"a registry's name":     {"weft.co.uk", "bob"},
		"a taken name":          {"weft.example.com", "alice"},
		"a reserved name":       {"weft.example.com", "admin"},
		"the server's own name": {"weft.localhost", "bob"},
	} {
		if w := start(c[0], c[1]); w.Code != 400 {
			t.Errorf("%s: %d, want 400", name, w.Code)
		}
	}

	for name, email := range map[string]string{"no email": "", "not an address": "bob", "a list": "a@example.org, b@example.org", "a display name": "Bob <bob@example.org>", "no dot": "bob@localhost"} {
		w := postForm(s, "www.localhost", "/signup", url.Values{"domain": {"weft.example.co.uk"}, "name": {"bob"}, "email": {email}}.Encode())
		if w.Code != 400 || !strings.Contains(w.Body.String(), "email address") {
			t.Errorf("%s: %d, want 400 about the email", name, w.Code)
		}
	}

	w := start("weft.example.co.uk", "bob")
	if w.Code != 200 {
		t.Fatalf("a good start: %d %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	m := regexp.MustCompile(`weft-verify=([0-9a-f]+)`).FindStringSubmatch(body)
	id := regexp.MustCompile(`name="id" value="([0-9a-f]+)"`).FindStringSubmatch(body)
	if m == nil || id == nil || !strings.Contains(body, "_weft.weft.example.co.uk") || !strings.Contains(body, "custom.localhost") {
		t.Fatalf("the instructions lack the record: %s", body)
	}
	if w := start("weft.example.co.uk", "robert"); w.Code != 400 {
		t.Errorf("the same domain twice: %d", w.Code)
	}

	check := func(path string, v url.Values) *httptest.ResponseRecorder {
		v.Set("id", id[1])
		return postForm(s, "www.localhost", path, v.Encode())
	}
	// no record yet
	if w := check("/signup/check", url.Values{}); w.Code != 422 || !strings.Contains(w.Body.String(), "not there yet") {
		t.Errorf("without the record: %d", w.Code)
	}
	// the account cannot be made without it, whatever the second page said
	if w := check("/signup/finish", url.Values{"password": {"a good password"}, "password2": {"a good password"}}); w.Code == 200 && strings.Contains(w.Body.String(), "is made") {
		t.Fatal("an account was made without the record")
	}
	txt["_weft.weft.example.co.uk"] = []string{"weft-verify=" + m[1]}
	if w := check("/signup/check", url.Values{}); w.Code != 200 || !strings.Contains(w.Body.String(), "Choose a password") {
		t.Fatalf("with the record: %d %s", w.Code, w.Body.String())
	}
	if w := check("/signup/finish", url.Values{"password": {"a good password"}, "password2": {"different one"}}); w.Code != 400 {
		t.Errorf("passwords that differ: %d", w.Code)
	}
	if w := check("/signup/finish", url.Values{"password": {"short"}, "password2": {"short"}}); w.Code != 400 {
		t.Errorf("a short password: %d", w.Code)
	}
	if s.st.UserExists("bob") {
		t.Fatal("a refused form made the account")
	}
	w = check("/signup/finish", url.Values{"password": {"a good password"}, "password2": {"a good password"}})
	if w.Code != 200 || !strings.Contains(w.Body.String(), "is made") {
		t.Fatalf("finish: %d %s", w.Code, w.Body.String())
	}
	sp, release, err := s.st.Space("bob")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := sp.CheckPassword("a good password"); err != nil {
		t.Errorf("the new password does not work: %v", err)
	}
	if d, err := s.st.DomainOf("bob"); err != nil || !d.Verified || d.Domain != "weft.example.co.uk" {
		t.Errorf("the domain: %+v %v", d, err)
	}
	if e := s.st.EmailOf("bob"); e != "bob@example.org" {
		t.Errorf("the account keeps the email from the form: %q", e)
	}
	// the refusals and the missing record were logged, with no email address in them
	logged, _ := s.st.SignupFailures(100)
	kinds := map[string]int{}
	for _, f := range logged {
		kinds[f.Kind]++
		if strings.Contains(f.Name+f.Domain+f.Detail, "example.org") { // the addresses typed in the forms above
			t.Errorf("an email address in the log: %+v", f)
		}
	}
	if kinds["refused"] < 6 || kinds["no record"] < 2 {
		t.Errorf("the log lacks the failures: %v", kinds)
	}
	// the sign-up is used up
	if w := check("/signup/finish", url.Values{"password": {"a good password"}, "password2": {"a good password"}}); w.Code != 410 {
		t.Errorf("a second finish: %d, want 410", w.Code)
	}
	// the counts say so
	if got := do(s, "GET", "www.localhost", "/status.json", "", "").Body.String(); !strings.Contains(got, `"signups":true`) || !strings.Contains(got, `"accounts":2`) {
		t.Errorf("status = %s", got)
	}

	// the places are all taken
	s.cfg.MaxUsers = 2
	if w := start("weft.example.org", "carol"); w.Code != 200 || !strings.Contains(w.Body.String(), "All places are taken") {
		t.Errorf("at the cap: %d %s", w.Code, w.Body.String())
	}
	if s.st.UserExists("carol") {
		t.Error("an account was made at the cap")
	}
}

// Browsers, feed readers and link previews ask for /favicon.ico whatever the page links; www answers it like every host,
// and the pages the server renders itself (sign-up, waiting list) link the icon.
func TestWWWHasAFavicon(t *testing.T) {
	s, _ := setup(t)
	s.cfg.SiteDir = t.TempDir() // no favicon.ico in it
	if w := do(s, "GET", "www.localhost", "/favicon.ico", "", ""); w.Code != 200 || w.Header().Get("Content-Type") != "image/x-icon" {
		t.Errorf("www /favicon.ico = %d %q", w.Code, w.Header().Get("Content-Type"))
	}
	if w := do(s, "GET", "www.localhost", "/static/apple-touch-icon.png", "", ""); w.Code != 200 || w.Header().Get("Content-Type") != "image/png" {
		t.Errorf("www apple touch icon = %d %q", w.Code, w.Header().Get("Content-Type"))
	}
	if w := do(s, "GET", "www.localhost", "/static/weft.css", "", ""); w.Code == 200 {
		t.Errorf("www serves the whole of /static/, want only the icon")
	}
	s.cfg.Signups = true
	w := do(s, "GET", "www.localhost", "/signup", "", "")
	for _, want := range []string{`rel="icon" href="/favicon.svg"`, `rel="icon" href="/favicon.ico"`, `rel="apple-touch-icon"`} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("the sign-up page lacks %s", want)
		}
	}
}

// The bare domain (weftseed.com) is not an account and not the landing page: it goes to www, keeping the path.
func TestBareDomainGoesToWWW(t *testing.T) {
	s, _ := setup(t)
	s.cfg.SiteDir = t.TempDir()
	s.cfg.Scheme = "https"
	w := do(s, "GET", "localhost", "/faq/?x=1", "", "")
	if w.Code != 301 || w.Header().Get("Location") != "https://www.localhost/faq/?x=1" {
		t.Errorf("bare domain = %d %q", w.Code, w.Header().Get("Location"))
	}
	if w := do(s, "GET", "alice.localhost", "/", "", ""); w.Code != 200 {
		t.Errorf("a user's address = %d", w.Code)
	}
	s.cfg.SiteDir = ""
	if w := do(s, "GET", "localhost", "/", "", ""); w.Code == 301 {
		t.Errorf("without a landing page the bare domain is left alone")
	}
}

// A server started for one account (-host): the account is served at the host, and its owner cannot change that.
func TestSingleHostServer(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if _, err := st.SetUpHost("me", "weft.example.org"); err != nil {
		t.Fatal(err)
	}
	s := New(Config{BaseDomain: "weft.example.org", Host: "weft.example.org", HostUser: "me", Scheme: "https"}, st)
	if w := do(s, "GET", "weft.example.org", "/", "", ""); w.Code != 200 || !strings.Contains(w.Body.String(), "me") {
		t.Errorf("the host: %d", w.Code)
	}
	if w := do(s, "GET", "weft.example.org", "/feed.xml", "", ""); w.Code != 200 || !strings.Contains(w.Header().Get("Content-Type"), "xml") {
		t.Errorf("the feed: %d %q", w.Code, w.Header().Get("Content-Type"))
	}
	if w := do(s, "GET", "other.example.org", "/", "", ""); w.Code == 200 {
		t.Errorf("another name is served: %d", w.Code)
	}
	for _, p := range []string{"/domain", "/domain/check", "/domain/remove"} {
		if w := do(s, "POST", "weft.example.org", p, "", ""); w.Code != 404 {
			t.Errorf("POST %s = %d, want 404", p, w.Code)
		}
	}
	// the daily checks leave it alone even though nothing could be reached
	s.checkDomains(context.Background(), time.Now().Add(100*24*time.Hour))
	if d, _ := st.DomainOf("me"); d == nil || !d.Active {
		t.Error("the address was taken back")
	}
}

// The landing page has a Markdown version, index.md, for readers that are not browsers: at /index.md, and at / for a
// reader that asks for Markdown and not for HTML. The page at / points to it.
func TestLandingInMarkdown(t *testing.T) {
	s, _ := setup(t)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "index.html"), []byte("<title>Landing</title>"), 0o644)
	s.cfg.SiteDir = dir
	get := func(path, accept string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "http://www.localhost"+path, nil)
		if accept != "" {
			r.Header.Set("Accept", accept)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	if w := get("/index.md", ""); w.Code != 404 {
		t.Errorf("without index.md: %d", w.Code)
	}
	if w := get("/", "text/markdown"); w.Body.String() != "<title>Landing</title>" {
		t.Errorf("without index.md, / gives %q", w.Body)
	}
	os.WriteFile(filepath.Join(dir, "index.md"), []byte("# Weft\n"), 0o644)
	for _, c := range []struct{ path, accept string }{{"/index.md", ""}, {"/", "text/markdown"}, {"/", "text/markdown, text/html;q=0.1"}} {
		w := get(c.path, c.accept)
		if w.Code != 200 || w.Body.String() != "# Weft\n" || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/markdown") {
			t.Errorf("%s as %q: %d %q %q", c.path, c.accept, w.Code, w.Header().Get("Content-Type"), w.Body)
		}
	}
	for _, accept := range []string{"", "text/html", "text/html,application/xhtml+xml,*/*;q=0.8", "*/*"} {
		w := get("/", accept)
		if w.Body.String() != "<title>Landing</title>" || !strings.Contains(w.Header().Get("Link"), `</index.md>; rel="alternate"; type="text/markdown"`) || !strings.Contains(w.Header().Get("Vary"), "Accept") {
			t.Errorf("/ as %q: %q link %q vary %q", accept, w.Body, w.Header().Get("Link"), w.Header().Get("Vary"))
		}
	}
	if w := get("/other/", "text/markdown"); w.Code != 404 {
		t.Errorf("another page asked for as Markdown: %d", w.Code)
	}
}
