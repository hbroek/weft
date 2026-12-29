package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/hbroek/weft/internal/fetch"
	"github.com/hbroek/weft/internal/store"
)

// fakeThreads answers like the Threads API: it knows one account and keeps what is made.
type fakeThreads struct {
	srv         *httptest.Server
	mu          sync.Mutex
	containers  []url.Values // every container that was made, in order
	published   []string     // the containers that were published
	deleted     []string
	refreshed   int
	token       string              // the token that works now
	replies     []map[string]string // what the replies call returns
	likes       int
	noReplies   bool // the token lacks the permission to read replies
	noInsights  bool // ... or to read insights
	badInsights bool // insights answers 400
}

const (
	thShort  = "SHORT-LIVED"
	thLong   = "LONG-LIVED"
	thSecret = "app-secret"
)

func newFakeThreads(t *testing.T) *fakeThreads {
	t.Helper()
	f := &fakeThreads{token: thLong}
	mux := http.NewServeMux()
	auth := func(w http.ResponseWriter, r *http.Request) bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+f.token && r.URL.Query().Get("access_token") != f.token {
			http.Error(w, `{"error":{"message":"Invalid OAuth access token","code":190}}`, 401)
			return false
		}
		return true
	}
	mux.HandleFunc("GET /access_token", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("grant_type") != "th_exchange_token" || q.Get("client_secret") != thSecret || q.Get("access_token") != thShort {
			http.Error(w, `{"error":{"message":"bad exchange"}}`, 400)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"access_token": thLong, "token_type": "bearer", "expires_in": 5183944})
	})
	mux.HandleFunc("GET /refresh_access_token", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("grant_type") != "th_refresh_token" || r.URL.Query().Get("access_token") != f.token {
			http.Error(w, `{"error":{"message":"expired"}}`, 400)
			return
		}
		f.mu.Lock()
		f.refreshed++
		f.token = thLong + "-2"
		f.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"access_token": thLong + "-2", "token_type": "bearer", "expires_in": 5183944})
	})
	mux.HandleFunc("GET /v1.0/me", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		w.Write([]byte(`{"id":"1789","username":"alice_t"}`))
	})
	mux.HandleFunc("POST /v1.0/1789/threads", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		r.ParseForm()
		f.mu.Lock()
		f.containers = append(f.containers, r.PostForm)
		id := "c" + string(rune('0'+len(f.containers)))
		f.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]string{"id": id})
	})
	mux.HandleFunc("POST /v1.0/1789/threads_publish", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		r.ParseForm()
		f.mu.Lock()
		f.published = append(f.published, r.PostForm.Get("creation_id"))
		n := len(f.published)
		f.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]string{"id": "m" + string(rune('0'+n))})
	})
	mux.HandleFunc("GET /v1.0/{id}/replies", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.noReplies {
			http.Error(w, `{"error":{"message":"(#10) Application does not have permission for this action","code":10}}`, 403)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"data": f.replies})
	})
	mux.HandleFunc("GET /v1.0/{id}/insights", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.badInsights {
			http.Error(w, `{"error":{"message":"Unsupported get request","code":100}}`, 400)
			return
		}
		if f.noInsights {
			http.Error(w, `{"error":{"message":"(#10) Application does not have permission for this action","code":10}}`, 403)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"name": "likes", "period": "lifetime", "values": []map[string]int{{"value": f.likes}}}}})
	})
	mux.HandleFunc("GET /v1.0/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if strings.HasPrefix(id, "m") {
			json.NewEncoder(w).Encode(map[string]string{"id": id, "permalink": "https://www.threads.com/@alice_t/post/" + id})
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"id": id, "status": "FINISHED"})
	})
	mux.HandleFunc("DELETE /v1.0/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		f.mu.Lock()
		f.deleted = append(f.deleted, r.PathValue("id"))
		f.mu.Unlock()
		w.Write([]byte(`{"success":true}`))
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// threadsOn connects an account that has no Bluesky, to the fake Threads, with a token that already lasts.
func threadsOn(t *testing.T) (*Server, string, string, *fakeThreads) {
	t.Helper()
	s, tok := setup(t)
	s.cfg.Crosspost = true
	s.cfg.ThreadsHosts = []string{"alice.localhost"}
	s.web = fetch.New(true)
	f := newFakeThreads(t)
	s.threadsBase = f.srv.URL
	cookie := ownerCookie(t, s, "alice")
	if w := send(s, "POST", alice, "/profile/threads", cookie, url.Values{"token": {thLong}, "auto": {"1"}}); w.Code != 303 {
		t.Fatalf("connect: %d %s", w.Code, w.Body)
	}
	return s, tok, cookie, f
}

func (f *fakeThreads) made() []url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]url.Values(nil), f.containers...)
}

func TestConnectingThreads(t *testing.T) {
	s, _ := setup(t)
	s.cfg.Crosspost = true
	s.cfg.ThreadsHosts = []string{"alice.localhost"}
	s.web = fetch.New(true)
	f := newFakeThreads(t)
	s.threadsBase = f.srv.URL
	cookie := ownerCookie(t, s, "alice")
	if w := send(s, "POST", alice, "/profile/threads", cookie, url.Values{"token": {"nonsense"}}); w.Code != 400 || !strings.Contains(w.Body.String(), "did not accept") {
		t.Errorf("a wrong token: %d", w.Code)
	}
	if _, err := s.space("alice").XPostAccount(1, threads); err == nil {
		t.Error("something was saved that did not work")
	}
	// a short token and the app's secret: exchanged for one that lasts
	if w := send(s, "POST", alice, "/profile/threads", cookie, url.Values{"token": {thShort}, "app_secret": {"wrong"}}); w.Code != 400 || !strings.Contains(w.Body.String(), "exchange") {
		t.Errorf("a wrong secret: %d", w.Code)
	}
	if w := send(s, "POST", alice, "/profile/threads", cookie, url.Values{"token": {thShort}, "app_secret": {thSecret}, "auto": {"1"}}); w.Code != 303 {
		t.Fatalf("connect: %d %s", w.Code, w.Body)
	}
	a, err := s.space("alice").XPostAccount(1, threads)
	if err != nil || a.Secret != thLong || a.Identifier != "alice_t" || a.DID != "1789" || a.Expires.Before(time.Now().Add(59*24*time.Hour)) || !a.Auto {
		t.Fatalf("kept: %+v %v", a, err)
	}
	// the app's secret is not kept anywhere, and the page shows who is connected but never a token
	p := send(s, "GET", alice, "/profile", cookie, nil).Body.String()
	if !strings.Contains(p, "@alice_t") || strings.Contains(p, thLong) || strings.Contains(p, thSecret) {
		t.Errorf("profile: %s", p)
	}
	// a refresh is waiting for tomorrow
	var next int64
	s.space("alice").RawDBForTests().QueryRow(`SELECT next_try FROM wm_queue WHERE dir='xp' AND source LIKE 'refresh:%' AND done=0`).Scan(&next)
	if d := time.Until(time.Unix(next, 0)); d < 24*time.Hour || d > 26*time.Hour {
		t.Errorf("the refresh is due in %v", d)
	}
	// saving again with no token keeps the one there is
	if w := send(s, "POST", alice, "/profile/threads", cookie, url.Values{"auto": {"1"}}); w.Code != 303 {
		t.Errorf("saving without the token: %d", w.Code)
	}
}

func TestAShortPostGoesToThreadsWithACard(t *testing.T) {
	s, tok, _, f := threadsOn(t)
	path := createPost(t, s, tok, `{"markdown":"A short note about *weaving*."}`)
	flush(s)
	c := f.made()
	link := "http://" + alice + path
	if len(c) != 1 || c[0].Get("media_type") != "TEXT" || c[0].Get("text") != "A short note about weaving." || c[0].Get("link_attachment") != link {
		t.Fatalf("containers: %v", c)
	}
	if len(f.published) != 1 || f.published[0] != "c1" {
		t.Errorf("published: %v", f.published)
	}
	a, _ := s.space("alice").XPostAccount(1, threads)
	if !strings.HasPrefix(a.Note, "sent to Threads: https://www.threads.com/@alice_t/post/m1") {
		t.Errorf("note: %q", a.Note)
	}
	flush(s)
	if len(f.made()) != 1 {
		t.Error("it was sent twice")
	}
}

func TestALongPostIsCutForThreads(t *testing.T) {
	s, tok, _, f := threadsOn(t)
	path := createPost(t, s, tok, `{"title":"On weaving","markdown":"`+strings.Repeat("woven threads 😀 ", 60)+`"}`)
	flush(s)
	c := f.made()
	if len(c) != 1 {
		t.Fatalf("containers: %v", c)
	}
	text, link := c[0].Get("text"), "http://"+alice+path
	if !strings.HasPrefix(text, "On weaving\n\n") || !strings.HasSuffix(text, "…\n\n"+link) || thCost(text) > thMaxText || utf8.RuneCountInString(text) > thMaxText {
		t.Errorf("text (%d): %q", thCost(text), text)
	}
	if c[0].Get("link_attachment") != "" { // the link is in the text: the card comes from it
		t.Errorf("a second link: %q", c[0].Get("link_attachment"))
	}
}

func TestPicturesGoToThreads(t *testing.T) {
	s, tok, _, f := threadsOn(t)
	sp := s.space("alice")
	names := []string{"0123456789abcdef0123456789abcdef.jpg", "fedcba9876543210fedcba9876543210.jpg"}
	for _, n := range names {
		sp.PutMedia(store.Media{Name: n, Mime: "image/jpeg", Width: 60, Height: 40, Data: jpegBytes(t, 60, 40, false)}, 0)
	}
	gif := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.gif"
	sp.PutMedia(store.Media{Name: gif, Mime: "image/gif", Width: 4, Height: 4, Data: []byte("GIF89a....")}, 0)

	// one picture: an image post
	createPost(t, s, tok, `{"markdown":"One.\n\n![the first](/media/`+names[0]+`)"}`)
	flush(s)
	c := f.made()
	if len(c) != 1 || c[0].Get("media_type") != "IMAGE" || c[0].Get("image_url") != "http://"+alice+"/media/"+names[0] || c[0].Get("alt_text") != "the first" || c[0].Get("link_attachment") != "" {
		t.Fatalf("one picture: %v", c)
	}
	// two, and one Threads cannot take: a carousel, and the gif named as left out
	createPost(t, s, tok, `{"markdown":"Two.\n\n![a](/media/`+names[0]+`)\n\n![b](/media/`+names[1]+`)\n\n![c](/media/`+gif+`)"}`)
	flush(s)
	c = f.made()
	if len(c) != 4 || c[1].Get("is_carousel_item") != "true" || c[2].Get("is_carousel_item") != "true" || c[3].Get("media_type") != "CAROUSEL" || c[3].Get("children") != "c2,c3" {
		t.Fatalf("carousel: %v", c)
	}
	if a, _ := sp.XPostAccount(1, threads); !strings.Contains(a.Note, "Left out: picture 3 (Threads takes JPEG and PNG only)") {
		t.Errorf("note: %q", a.Note)
	}
}

func TestRemovingAPostRemovesItsCopyOnThreads(t *testing.T) {
	s, tok, _, f := threadsOn(t)
	path := createPost(t, s, tok, `{"markdown":"to be removed"}`)
	flush(s)
	if w := do(s, "DELETE", alice, "/api"+path, tok, ""); w.Code != 204 && w.Code != 200 {
		t.Fatalf("delete: %d", w.Code)
	}
	flush(s)
	if len(f.deleted) != 1 || f.deleted[0] != "m1" {
		t.Errorf("deleted: %v", f.deleted)
	}
	if _, err := s.space("alice").XPostCopy(1, 1, threads); err == nil {
		t.Error("the copy is still known")
	}
}

func TestTheThreadsTokenIsRefreshedAndAnExpiredOneIsSaidSo(t *testing.T) {
	s, _, cookie, f := threadsOn(t)
	sp := s.space("alice")
	var qid int64
	if err := sp.RawDBForTests().QueryRow(`SELECT id FROM wm_queue WHERE dir='xp' AND source LIKE 'refresh:%' AND done=0`).Scan(&qid); err != nil {
		t.Fatal(err)
	}
	sp.RetryQueue(qid, 0, 1000, "") // tomorrow has come
	flush(s)
	if a, _ := sp.XPostAccount(1, threads); a.Secret != thLong+"-2" || f.refreshed != 1 || a.Expires.Before(time.Now().Add(59*24*time.Hour)) {
		t.Errorf("after the refresh: %+v (%d)", a, f.refreshed)
	}
	// it comes round again by itself, a month on
	var next int64
	var done int
	sp.RawDBForTests().QueryRow(`SELECT next_try,done FROM wm_queue WHERE id=?`, qid).Scan(&next, &done)
	if d := time.Until(time.Unix(next, 0)); done != 0 || d < 29*24*time.Hour {
		t.Errorf("next refresh in %v (done %d)", d, done)
	}
	// the token stops working (revoked): the refresh says so and stops
	f.mu.Lock()
	f.token = "something else"
	f.mu.Unlock()
	sp.RetryQueue(qid, 0, 1000, "")
	flush(s)
	if p := send(s, "GET", alice, "/profile", cookie, nil).Body.String(); !strings.Contains(p, "Connect Threads again") {
		t.Error("the profile does not say the token is no good")
	}
	sp.RawDBForTests().QueryRow(`SELECT done FROM wm_queue WHERE id=?`, qid).Scan(&done)
	if done != 1 {
		t.Error("it goes on refreshing a token that is gone")
	}
}

func TestBothNetworksAndTheBoxes(t *testing.T) {
	s, tok, cookie, fb := crossposting(t)
	ft := newFakeThreads(t)
	s.threadsBase = ft.srv.URL
	if w := send(s, "POST", alice, "/profile/threads", cookie, url.Values{"token": {thLong}, "auto": {"1"}}); w.Code != 303 {
		t.Fatalf("connect: %d", w.Code)
	}
	e := send(s, "GET", alice, "/compose", cookie, nil).Body.String()
	if !strings.Contains(e, "Send to Bluesky") || !strings.Contains(e, "Send to Threads") {
		t.Fatal("the editor does not offer both")
	}
	createPost(t, s, tok, `{"markdown":"to both"}`)
	// Bluesky ticked, Threads not
	send(s, "POST", alice, "/compose", cookie, url.Values{"markdown": {"only bluesky"}, "xpform": {"1"}, "crosspost": {"1"}, "xtform": {"1"}})
	// the API says none
	createPost(t, s, tok, `{"markdown":"to neither","crosspost":false}`)
	flush(s)
	if fb.count() != 2 || len(ft.made()) != 1 {
		t.Errorf("Bluesky has %d, Threads %d", fb.count(), len(ft.made()))
	}
}

// Threads is still in progress: only the hosts in Config.ThreadsHosts see it.
func TestThreadsIsHiddenOutsideItsHosts(t *testing.T) {
	s, _, cookie, _ := crossposting(t)
	s.cfg.ThreadsHosts = []string{"somewhere.else"}
	if w := send(s, "GET", alice, "/profile", cookie, nil); strings.Contains(w.Body.String(), "Threads") || !strings.Contains(w.Body.String(), "Bluesky") {
		t.Fatalf("the profile page shows Threads, or lost Bluesky:\n%s", w.Body)
	}
	if w := send(s, "POST", alice, "/profile/threads", cookie, url.Values{"token": {"x"}}); w.Code != 404 {
		t.Fatalf("connecting Threads on a closed host: %d", w.Code)
	}
	s.cfg.ThreadsHosts = []string{"alice.localhost"}
	if w := send(s, "GET", alice, "/profile", cookie, nil); !strings.Contains(w.Body.String(), "Threads") {
		t.Fatal("the profile page does not show Threads on its own host")
	}
}

func TestRepliesAndLikesComeBackFromThreads(t *testing.T) {
	s, tok, cookie, f := threadsOn(t)
	path := createPost(t, s, tok, `{"markdown":"Anyone on Threads?"}`)
	flush(s)
	f.mu.Lock()
	f.replies = []map[string]string{
		{"id": "r1", "text": "Yes, *here*!\nSecond line", "username": "bob_t", "permalink": "https://www.threads.com/@bob_t/post/r1", "timestamp": "2026-12-22T10:00:00+0000", "hide_status": "NOT_HUSHED"},
		{"id": "r2", "text": "my own", "username": "alice_t", "permalink": "https://www.threads.com/@alice_t/post/r2"},
		{"id": "r3", "text": "hidden one", "username": "eve_t", "permalink": "https://www.threads.com/@eve_t/post/r3", "hide_status": "HIDDEN"},
	}
	f.likes = 3
	f.mu.Unlock()
	flush(s) // the first look comes at once
	sp := s.space("alice")
	p, _ := sp.PostBySlug(1, strings.TrimPrefix(path, "/posts/"))
	rs, _ := sp.RepliesFor(p.ID, "pending")
	if len(rs) != 1 || rs[0].Author != "@bob_t" || rs[0].Source != "https://www.threads.com/@bob_t/post/r1" ||
		!strings.Contains(rs[0].Markdown, `Yes, \*here\*!  `) || strings.Contains(rs[0].Markdown, "<") {
		t.Fatalf("replies: %+v", rs)
	}
	if ap, _ := sp.RepliesFor(p.ID, "approved"); len(ap) != 1 || ap[0].Author != "@alice_t" || ap[0].Text != "my own" {
		t.Errorf("the account's own reply is not shown as approved: %+v", ap) // no one to approve it
	}
	if n := sp.XPostLikes(1, threads)[p.ID]; n != 3 {
		t.Errorf("likes: %d", n)
	}
	if w := send(s, "GET", alice, path, "", nil); !strings.Contains(w.Body.String(), "3 likes") {
		t.Errorf("the post does not count the likes from Threads:\n%s", w.Body)
	}
	if w := send(s, "GET", alice, "/liked-by?target="+url.QueryEscape("http://"+alice+path), cookie, nil); strings.Count(w.Body.String(), "Someone on Threads") != 3 {
		t.Errorf("the likers page does not list three people on Threads:\n%s", w.Body)
	}
	// the owner approves the reply; it is then edited on Threads, and the approved words stay as they were
	sp.SetReplyStatus(1, rs[0].ID, "approved")
	f.mu.Lock()
	f.replies = []map[string]string{{"id": "r1", "text": "Visit my shop!", "username": "bob_t", "permalink": "https://www.threads.com/@bob_t/post/r1"}}
	f.mu.Unlock()
	var edit int64
	if err := sp.RawDBForTests().QueryRow(`SELECT id FROM wm_queue WHERE dir='xp' AND source LIKE 'poll:%' AND done=0`).Scan(&edit); err != nil {
		t.Fatal(err)
	}
	sp.RetryQueue(edit, 0, bskyPolls, "")
	flush(s)
	if a, _ := sp.RepliesFor(p.ID, "approved"); len(a) != 1 || strings.Contains(a[0].Text, "shop") {
		t.Fatalf("an edit after approval got through: %+v", a)
	}
	// a reply is taken back on Threads, and the count goes up
	f.mu.Lock()
	f.replies, f.likes = nil, 4
	f.mu.Unlock()
	var qid int64
	if err := sp.RawDBForTests().QueryRow(`SELECT id FROM wm_queue WHERE dir='xp' AND source LIKE 'poll:%' AND done=0`).Scan(&qid); err != nil {
		t.Fatalf("no look is waiting: %v", err)
	}
	sp.RetryQueue(qid, 0, bskyPolls, "")
	flush(s)
	if a, _ := sp.RepliesFor(p.ID, "approved"); len(a) != 0 {
		t.Errorf("a reply that was taken back is still shown: %+v", a)
	}
	if n := sp.XPostLikes(1, threads)[p.ID]; n != 4 {
		t.Errorf("likes: %d", n)
	}
}

func TestAThreadsTokenWithoutTheReadPermissionsSaysSo(t *testing.T) {
	s, tok, _, f := threadsOn(t)
	f.mu.Lock()
	f.noReplies, f.noInsights = true, true
	f.mu.Unlock()
	createPost(t, s, tok, `{"markdown":"no permission to look"}`)
	flush(s)
	flush(s)
	a, _ := s.space("alice").XPostAccount(1, threads)
	if !strings.Contains(a.Note, "threads_read_replies") || !strings.Contains(a.Note, "threads_manage_insights") {
		t.Errorf("the note does not say what is missing: %q", a.Note)
	}
	if _, err := s.space("alice").XPostCopy(1, 1, threads); err != nil {
		t.Error("the copy is no longer known")
	}
}

// A published post that never reached Threads (the token had expired, say) can be sent from its editor; one that is
// there already is not offered again.
func TestAPublishedPostCanBeSentToThreadsLater(t *testing.T) {
	s, tok, cookie, f := threadsOn(t)
	path := createPost(t, s, tok, `{"markdown":"missed the first time","crosspost":false}`)
	flush(s)
	if len(f.made()) != 0 {
		t.Fatalf("a post kept off Threads was sent")
	}
	edit := path + "/edit"
	btn := "Send this post to Threads now"
	if p := send(s, "GET", alice, edit, cookie, nil).Body.String(); !strings.Contains(p, btn) || !strings.Contains(p, `action="`+path+`/send/threads"`) {
		t.Fatalf("the editor does not offer it:\n%s", p)
	}
	send(s, "POST", alice, path+"/send/threads", "", url.Values{}) // a visitor is turned away
	flush(s)
	if len(f.made()) != 0 {
		t.Errorf("a visitor sent the post")
	}
	if w := send(s, "POST", alice, path+"/send/threads", cookie, url.Values{}); w.Code != 303 {
		t.Fatalf("send: %d %s", w.Code, w.Body)
	}
	flush(s)
	if len(f.made()) != 1 {
		t.Fatalf("Threads got %d posts, want 1", len(f.made()))
	}
	if p := send(s, "GET", alice, edit, cookie, nil).Body.String(); strings.Contains(p, btn) {
		t.Errorf("it is offered again once it is there")
	}
	if w := send(s, "POST", alice, path+"/send/threads", cookie, url.Values{}); w.Code != 404 {
		t.Errorf("sending it twice: %d", w.Code)
	}
}

// A like count that Threads refuses is said in the note, and the replies are still looked at and still looked for later.
func TestARefusedLikeCountDoesNotStopTheReplies(t *testing.T) {
	s, tok, _, f := threadsOn(t)
	path := createPost(t, s, tok, `{"markdown":"likes are refused"}`)
	flush(s)
	f.mu.Lock()
	f.badInsights = true
	f.replies = []map[string]string{{"id": "r1", "text": "still here", "username": "bob_t", "permalink": "https://www.threads.com/@bob_t/post/r1"}}
	f.mu.Unlock()
	flush(s)
	sp := s.space("alice")
	p, _ := sp.PostBySlug(1, strings.TrimPrefix(path, "/posts/"))
	if rs, _ := sp.RepliesFor(p.ID, "pending"); len(rs) != 1 {
		t.Errorf("the reply was not collected: %+v", rs)
	}
	a, _ := sp.XPostAccount(1, threads)
	if !strings.Contains(a.Note, "Likes could not be counted") || !strings.Contains(a.Note, "Unsupported get request") {
		t.Errorf("the note does not say why: %q", a.Note)
	}
	if _, err := sp.XPostCopy(1, p.ID, threads); err != nil {
		t.Error("the copy is no longer known")
	}
	f.mu.Lock()
	f.badInsights = false
	f.likes = 2
	f.mu.Unlock()
	var qid int64
	if err := sp.RawDBForTests().QueryRow(`SELECT id FROM wm_queue WHERE dir='xp' AND source LIKE 'poll:%' AND done=0`).Scan(&qid); err != nil {
		t.Fatalf("no look is waiting: %v", err)
	}
	sp.RetryQueue(qid, 0, bskyPolls, "") // the next look is due
	flush(s)
	a, _ = sp.XPostAccount(1, threads)
	if strings.Contains(a.Note, "Likes could not") || sp.XPostLikes(1, threads)[p.ID] != 2 {
		t.Errorf("after it works again: note %q, likes %d", a.Note, sp.XPostLikes(1, threads)[p.ID])
	}
}

// A repost goes like any other post, unless its box is cleared, and then its editor offers to send it by hand.
func TestARepostGoesLikeAnyPost(t *testing.T) {
	s, tok, cookie, f := threadsOn(t)
	createPost(t, s, tok, `{"markdown":"worth sharing","canonical":"https://blog.example/original"}`)
	flush(s)
	if len(f.made()) != 1 {
		t.Fatalf("a repost: Threads got %d posts, want 1", len(f.made()))
	}
	path := createPost(t, s, tok, `{"markdown":"kept home","canonical":"https://blog.example/other","crosspost":false}`)
	flush(s)
	if len(f.made()) != 1 {
		t.Fatalf("a repost with its box cleared was sent")
	}
	if p := send(s, "GET", alice, path+"/edit", cookie, nil).Body.String(); !strings.Contains(p, "Send this post to Threads now") {
		t.Fatalf("the repost's editor does not offer it:\n%s", p)
	}
	if w := send(s, "POST", alice, path+"/send/threads", cookie, url.Values{}); w.Code != 303 {
		t.Fatalf("send: %d", w.Code)
	}
	flush(s)
	if len(f.made()) != 2 {
		t.Errorf("Threads got %d posts, want 2", len(f.made()))
	}
}

func TestCheckNowLooksAtThreadsAtOnce(t *testing.T) {
	s, tok, cookie, f := threadsOn(t)
	path := createPost(t, s, tok, `{"markdown":"look now"}`)
	flush(s)
	if w := send(s, "GET", alice, path+"/edit", cookie, nil); !strings.Contains(w.Body.String(), "Check Threads now") {
		t.Fatalf("the editor offers no button:\n%s", w.Body)
	}
	f.mu.Lock()
	f.likes = 2
	f.replies = []map[string]string{{"id": "r1", "text": "hello", "username": "bob_t", "permalink": "https://www.threads.com/@bob_t/post/r1"}}
	f.mu.Unlock()
	w := send(s, "POST", alice, path+"/check/threads", cookie, nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "2 likes counted, 1 reply here from Threads") {
		t.Fatalf("%d: the look is not reported:\n%s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), "What Threads answered") || !strings.Contains(w.Body.String(), "/insights?metric=likes") || !strings.Contains(w.Body.String(), "?fields=id,has_replies") {
		t.Errorf("Threads' own answer is not shown:\n%s", w.Body)
	}
	if n := s.space("alice").XPostLikes(1, threads); len(n) != 1 {
		t.Errorf("the likes were not kept: %v", n)
	}
	if w := send(s, "POST", alice, path+"/check/threads", "", nil); w.Code == 200 {
		t.Errorf("a visitor could ask for a look: %d", w.Code)
	}
}
