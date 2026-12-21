package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/hbroek/weft/internal/fetch"
	"github.com/hbroek/weft/internal/store"
)

const appPassword = "abcd-efgh-ijkl-mnop"

// fakeBluesky is a server that answers like Bluesky's: it signs in one account and keeps the records it is given.
type fakeBluesky struct {
	srv     *httptest.Server
	mu      sync.Mutex
	records map[string]map[string]any // rkey -> record
	deleted []string
	signIns int
	down    bool // answer 503 to creating a record
}

func newFakeBluesky(t *testing.T) *fakeBluesky {
	t.Helper()
	f := &fakeBluesky{records: map[string]map[string]any{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /xrpc/com.atproto.server.createSession", func(w http.ResponseWriter, r *http.Request) {
		var in map[string]string
		json.NewDecoder(r.Body).Decode(&in)
		f.mu.Lock()
		f.signIns++
		f.mu.Unlock()
		if in["password"] != appPassword || in["identifier"] != "alice.test" {
			http.Error(w, `{"error":"AuthenticationRequired"}`, 401)
			return
		}
		w.Write([]byte(`{"did":"did:plc:alice","accessJwt":"jwt-1","handle":"alice.test"}`))
	})
	mux.HandleFunc("POST /xrpc/com.atproto.repo.createRecord", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer jwt-1" {
			http.Error(w, `{"error":"AuthRequired"}`, 401)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.down {
			http.Error(w, "busy", 503)
			return
		}
		var in struct {
			Repo, Collection string
			Record           map[string]any
		}
		json.NewDecoder(r.Body).Decode(&in)
		if in.Repo != "did:plc:alice" || in.Collection != "app.bsky.feed.post" {
			http.Error(w, `{"error":"InvalidRequest"}`, 400)
			return
		}
		rkey := "3k" + string(rune('a'+len(f.records)))
		f.records[rkey] = in.Record
		json.NewEncoder(w).Encode(map[string]string{"uri": "at://did:plc:alice/app.bsky.feed.post/" + rkey, "cid": "bafy" + rkey})
	})
	mux.HandleFunc("POST /xrpc/com.atproto.repo.deleteRecord", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Repo, Collection, Rkey string }
		json.NewDecoder(r.Body).Decode(&in)
		f.mu.Lock()
		defer f.mu.Unlock()
		delete(f.records, in.Rkey)
		f.deleted = append(f.deleted, in.Rkey)
		w.Write([]byte(`{}`))
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// only is the one record there is.
func (f *fakeBluesky) only(t *testing.T) map[string]any {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.records) != 1 {
		t.Fatalf("%d records on Bluesky, want 1", len(f.records))
	}
	for _, r := range f.records {
		return r
	}
	return nil
}

func (f *fakeBluesky) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.records)
}

// crossposting is an account that has connected to the fake Bluesky.
func crossposting(t *testing.T) (*Server, string, string, *fakeBluesky) {
	t.Helper()
	s, tok := setup(t)
	s.cfg.Crosspost = true
	s.web = fetch.New(true)
	f := newFakeBluesky(t)
	cookie := ownerCookie(t, s, "alice")
	w := send(s, "POST", alice, "/profile/bluesky", cookie, url.Values{"identifier": {"@alice.test"}, "secret": {appPassword}, "server": {f.srv.URL}, "auto": {"1"}})
	if w.Code != 303 {
		t.Fatalf("connect: %d %s", w.Code, w.Body)
	}
	return s, tok, cookie, f
}

func TestConnectingChecksThePassword(t *testing.T) {
	s, _ := setup(t)
	s.cfg.Crosspost = true
	s.web = fetch.New(true)
	f := newFakeBluesky(t)
	cookie := ownerCookie(t, s, "alice")
	form := func(pw, server string) url.Values {
		return url.Values{"identifier": {"alice.test"}, "secret": {pw}, "server": {server}, "auto": {"1"}}
	}
	if w := send(s, "POST", alice, "/profile/bluesky", cookie, form("wrong", f.srv.URL)); w.Code != 400 || !strings.Contains(w.Body.String(), "did not accept") {
		t.Errorf("a wrong password: %d", w.Code)
	}
	if w := send(s, "POST", alice, "/profile/bluesky", cookie, form(appPassword, "http://example.com")); w.Code != 400 || !strings.Contains(w.Body.String(), "https://") {
		t.Errorf("a password must not go over http to another computer: %d", w.Code)
	}
	if _, err := s.space("alice").XPostAccount(1, bluesky); err == nil {
		t.Error("something was saved that did not work")
	}
	if w := send(s, "POST", alice, "/profile/bluesky", cookie, form(appPassword, f.srv.URL)); w.Code != 303 {
		t.Fatalf("a right one: %d", w.Code)
	}
	// the profile shows it was set up, and never the password
	p := send(s, "GET", alice, "/profile", cookie, nil)
	if !strings.Contains(p.Body.String(), `value="alice.test"`) || strings.Contains(p.Body.String(), appPassword) {
		t.Errorf("profile: %s", p.Body)
	}
	// saving again without typing the password keeps it
	if w := send(s, "POST", alice, "/profile/bluesky", cookie, form("", f.srv.URL)); w.Code != 303 {
		t.Errorf("saving without the password: %d", w.Code)
	}
}

func TestOffWhenTheOperatorHasNotAllowedIt(t *testing.T) {
	s, _ := setup(t)
	cookie := ownerCookie(t, s, "alice")
	if w := send(s, "POST", alice, "/profile/bluesky", cookie, url.Values{"identifier": {"a"}, "secret": {"b"}}); w.Code != 404 {
		t.Errorf("%d", w.Code)
	}
	if p := send(s, "GET", alice, "/profile", cookie, nil); strings.Contains(p.Body.String(), "Bluesky") {
		t.Error("the profile offers it")
	}
}

func TestAShortPostGoesWholeWithACard(t *testing.T) {
	s, tok, _, f := crossposting(t)
	path := createPost(t, s, tok, `{"markdown":"A short note about *weaving*."}`)
	flush(s)
	rec := f.only(t)
	if rec["text"] != "A short note about weaving." {
		t.Errorf("text: %q", rec["text"])
	}
	ext := rec["embed"].(map[string]any)["external"].(map[string]any)
	if ext["uri"] != "http://"+alice+path {
		t.Errorf("the card links to %v", ext["uri"])
	}
	if rec["facets"] != nil {
		t.Errorf("facets: %v", rec["facets"])
	}
	flush(s)
	if f.count() != 1 {
		t.Error("it was sent twice")
	}
	if a, _ := s.space("alice").XPostAccount(1, bluesky); !strings.HasPrefix(a.Note, "sent to Bluesky") {
		t.Errorf("note: %q", a.Note)
	}
}

func TestALongPostIsCutAndLinked(t *testing.T) {
	s, tok, _, f := crossposting(t)
	words := strings.Repeat("woven threads ", 60)
	path := createPost(t, s, tok, `{"title":"On weaving","markdown":"`+words+`é😀"}`)
	flush(s)
	rec := f.only(t)
	text := rec["text"].(string)
	link := "http://" + alice + path
	if !strings.HasPrefix(text, "On weaving\n\n") || !strings.HasSuffix(text, "…\n\n"+link) {
		t.Errorf("text: %q", text)
	}
	if utf8.RuneCountInString(text) > 300 || len(text) > 3000 {
		t.Errorf("%d characters", utf8.RuneCountInString(text))
	}
	facets := rec["facets"].([]any)
	idx := facets[0].(map[string]any)["index"].(map[string]any)
	if got := text[int(idx["byteStart"].(float64)):int(idx["byteEnd"].(float64))]; got != link {
		t.Errorf("the link facet marks %q", got)
	}
}

func TestRepliesAndRepostsStayHome(t *testing.T) {
	s, tok, _, f := crossposting(t)
	createPost(t, s, tok, `{"markdown":"a repost","canonical":"https://example.com/original"}`)
	createPost(t, s, tok, `{"markdown":"a reply","in_reply_to":"https://example.com/post"}`)
	flush(s)
	if f.count() != 0 {
		t.Errorf("%d records", f.count())
	}
}

func TestRemovingAPostRemovesItsCopy(t *testing.T) {
	s, tok, _, f := crossposting(t)
	path := createPost(t, s, tok, `{"markdown":"to be removed"}`)
	flush(s)
	f.only(t)
	if w := do(s, "DELETE", alice, "/api"+path, tok, ""); w.Code != 204 && w.Code != 200 {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	flush(s)
	if f.count() != 0 || len(f.deleted) != 1 {
		t.Errorf("records %d, deleted %v", f.count(), f.deleted)
	}
}

func TestAServerThatIsBusyIsTriedAgainAndAWrongPasswordIsNot(t *testing.T) {
	s, tok, cookie, f := crossposting(t)
	f.down = true
	createPost(t, s, tok, `{"markdown":"waits"}`)
	flush(s)
	if f.count() != 0 {
		t.Fatal("sent while the server was down")
	}
	if a, _ := s.space("alice").XPostAccount(1, bluesky); !strings.Contains(a.Note, "503") {
		t.Errorf("note: %q", a.Note)
	}
	f.down = false
	sp := s.space("alice")
	var qid int64
	if err := sp.RawDBForTests().QueryRow(`SELECT id FROM wm_queue WHERE dir='xp' AND done=0`).Scan(&qid); err != nil {
		t.Fatalf("the post is not waiting: %v", err)
	}
	sp.RetryQueue(qid, 0, 12, "waiting") // the wait is over
	flush(s)
	if f.count() != 1 {
		t.Errorf("it did not go when the server came back: %d", f.count())
	}

	// the password was revoked on Bluesky: say so and do not keep trying
	if err := s.space("alice").XPostSave(1, store.XAccount{Network: bluesky, Server: f.srv.URL, Identifier: "alice.test", Secret: "revoked", Auto: true}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	before := f.signIns
	f.mu.Unlock()
	createPost(t, s, tok, `{"markdown":"no luck"}`)
	flush(s)
	flush(s)
	f.mu.Lock()
	tries := f.signIns - before
	f.mu.Unlock()
	if tries != 1 {
		t.Errorf("%d sign-ins for a password that was refused", tries)
	}
	if p := send(s, "GET", alice, "/profile", cookie, nil); !strings.Contains(p.Body.String(), "did not accept") {
		t.Error("the profile does not say it failed")
	}
}

func TestBlueskyText(t *testing.T) {
	link := "https://x.example/posts/a"
	for _, c := range []struct{ title, body, want string }{
		{"", "hello", "hello"},
		{"A title", "", "A title\n\n" + link},
		{"A title", "words", "A title\n\nwords\n\n" + link},
	} {
		if got := bskyText(c.title, c.body, link); got != c.want {
			t.Errorf("%q %q: %q", c.title, c.body, got)
		}
	}
	long := strings.Repeat("é", 400)
	if got := bskyText("", long, link); !strings.HasSuffix(got, "…\n\n"+link) || utf8.RuneCountInString(got) > 300 {
		t.Errorf("long: %d runes", utf8.RuneCountInString(got))
	}
	many := strings.Repeat("😀", 290) // 290 characters but 1160 bytes: fits
	if got := bskyText("", many, link); got != many {
		t.Error("a post that fits was cut")
	}
	big := strings.Repeat("😀", 299) // 299 characters, 1196 bytes
	if got := bskyText("", big, link); len(got) > 3000 {
		t.Errorf("%d bytes", len(got))
	}
}
