package web

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"math/rand"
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
	down    bool  // answer 503 to creating a record
	blobs   []int // sizes of the pictures uploaded
	replies []fakeReply
	likers  []fakeActor
	gone    bool   // the post is no longer there
	handle  string // the account's handle now (alice.test until it is changed)
}

type fakeActor struct{ DID, Handle, Name string }
type fakeReply struct {
	Actor      fakeActor
	Rkey, Text string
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
		f.mu.Lock()
		handle := f.handle
		f.mu.Unlock()
		if handle == "" {
			handle = "alice.test"
		}
		if in["password"] != appPassword || (in["identifier"] != handle && in["identifier"] != "did:plc:alice") {
			http.Error(w, `{"error":"AuthenticationRequired"}`, 401)
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"did": "did:plc:alice", "accessJwt": "jwt-1", "handle": handle})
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
	mux.HandleFunc("POST /xrpc/com.atproto.repo.uploadBlob", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.blobs = append(f.blobs, len(b))
		f.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"blob": map[string]any{"$type": "blob", "ref": map[string]string{"$link": "bafkreiblob"}, "mimeType": r.Header.Get("Content-Type"), "size": len(b)}})
	})
	mux.HandleFunc("GET /xrpc/app.bsky.feed.getPostThread", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.gone {
			http.Error(w, `{"error":"NotFound"}`, 400)
			return
		}
		uri := r.URL.Query().Get("uri")
		var rs []map[string]any
		for _, x := range f.replies {
			rs = append(rs, map[string]any{"$type": "app.bsky.feed.defs#threadViewPost", "post": map[string]any{
				"uri":    "at://" + x.Actor.DID + "/app.bsky.feed.post/" + x.Rkey,
				"author": map[string]string{"did": x.Actor.DID, "handle": x.Actor.Handle, "displayName": x.Actor.Name},
				"record": map[string]any{"$type": "app.bsky.feed.post", "text": x.Text, "createdAt": "2026-12-20T10:00:00.000Z", "reply": map[string]any{"parent": map[string]string{"uri": uri}}},
			}})
		}
		json.NewEncoder(w).Encode(map[string]any{"thread": map[string]any{"post": map[string]string{"uri": uri}, "replies": rs}})
	})
	mux.HandleFunc("GET /xrpc/app.bsky.feed.getLikes", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		var ls []map[string]any
		for _, x := range f.likers {
			ls = append(ls, map[string]any{"actor": map[string]string{"did": x.DID, "handle": x.Handle, "displayName": x.Name}})
		}
		json.NewEncoder(w).Encode(map[string]any{"likes": ls})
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
	s.cfg.ThreadsHosts = []string{"alice.localhost"}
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

// A reply stays home; a repost goes like any post, unless it is kept off.
func TestRepliesStayHomeAndRepostsGo(t *testing.T) {
	s, tok, _, f := crossposting(t)
	createPost(t, s, tok, `{"markdown":"a reply","in_reply_to":"https://example.com/post"}`)
	flush(s)
	if f.count() != 0 {
		t.Errorf("a reply went: %d records", f.count())
	}
	createPost(t, s, tok, `{"markdown":"a repost","canonical":"https://example.com/original"}`)
	flush(s)
	if f.count() != 1 {
		t.Errorf("a repost: %d records, want 1", f.count())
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
	if tries != 2 { // the new post, and the look at the first one for replies; neither is tried again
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
		if got := bskyText(c.title, c.body, link, false); got != c.want {
			t.Errorf("%q %q: %q", c.title, c.body, got)
		}
	}
	long := strings.Repeat("é", 400)
	if got := bskyText("", long, link, false); !strings.HasSuffix(got, "…\n\n"+link) || utf8.RuneCountInString(got) > 300 {
		t.Errorf("long: %d runes", utf8.RuneCountInString(got))
	}
	many := strings.Repeat("😀", 290) // 290 characters but 1160 bytes: fits
	if got := bskyText("", many, link, false); got != many {
		t.Error("a post that fits was cut")
	}
	big := strings.Repeat("😀", 299) // 299 characters, 1196 bytes
	if got := bskyText("", big, link, false); len(got) > 3000 {
		t.Errorf("%d bytes", len(got))
	}
}

func TestTheBoxDecidesWhetherAPostGoesToBluesky(t *testing.T) {
	s, tok, cookie, f := crossposting(t)
	if w := send(s, "GET", alice, "/compose", cookie, nil); !strings.Contains(w.Body.String(), `name="crosspost" value="1" checked> Send to Bluesky`) {
		t.Error("the editor has no box")
	}
	// not ticked: it stays home
	send(s, "POST", alice, "/compose", cookie, url.Values{"markdown": {"private-ish thought"}, "xpform": {"1"}})
	// the API says the same
	createPost(t, s, tok, `{"markdown":"api thought","crosspost":false}`)
	flush(s)
	if f.count() != 0 {
		t.Fatalf("%d posts went that were kept off", f.count())
	}
	// ticked: it goes
	send(s, "POST", alice, "/compose", cookie, url.Values{"markdown": {"for everyone"}, "xpform": {"1"}, "crosspost": {"1"}})
	flush(s)
	if f.count() != 1 {
		t.Errorf("%d posts", f.count())
	}
}

func TestTheChoiceSurvivesSavingWithoutPublishing(t *testing.T) {
	s, _, cookie, f := crossposting(t)
	w := send(s, "POST", alice, "/compose", cookie, url.Values{"markdown": {"draft thought"}, "unpublished": {"1"}, "xpform": {"1"}})
	if w.Code != 303 && w.Code != 200 {
		t.Fatalf("save: %d", w.Code)
	}
	slug := ""
	if ps, _ := s.space("alice").UnpublishedPosts(1, 5); len(ps) == 1 {
		slug = ps[0].Slug
	} else {
		t.Fatal("no draft")
	}
	if e := send(s, "GET", alice, "/posts/"+slug+"/edit", cookie, nil); !strings.Contains(e.Body.String(), `name="crosspost" value="1"`) || strings.Contains(e.Body.String(), `name="crosspost" value="1" checked`) {
		t.Error("the box is ticked when a draft that was kept off is opened")
	}
	if p := send(s, "POST", alice, "/posts/"+slug+"/publish", cookie, nil); p.Code != 303 {
		t.Fatalf("publish: %d", p.Code)
	}
	flush(s)
	if f.count() != 0 {
		t.Error("a post that was kept off went when it was published")
	}
}

func jpegBytes(t *testing.T, w, h int, noisy bool) []byte {
	t.Helper()
	im := image.NewRGBA(image.Rect(0, 0, w, h))
	rng := rand.New(rand.NewSource(1))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := color.RGBA{uint8(x), uint8(y), 90, 255}
			if noisy {
				c = color.RGBA{uint8(rng.Intn(256)), uint8(rng.Intn(256)), uint8(rng.Intn(256)), 255}
			}
			im.Set(x, y, c)
		}
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, im, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestPicturesGoWithThePost(t *testing.T) {
	s, tok, _, f := crossposting(t)
	sp := s.space("alice")
	small, big := "0123456789abcdef0123456789abcdef.jpg", "fedcba9876543210fedcba9876543210.jpg"
	sd, bd := jpegBytes(t, 60, 40, false), jpegBytes(t, 1500, 1500, true)
	if len(bd) <= bskyMaxImage {
		t.Fatalf("the big test picture is only %d bytes", len(bd))
	}
	for name, d := range map[string][]byte{small: sd, big: bd} {
		if _, err := sp.PutMedia(store.Media{Name: name, Mime: "image/jpeg", Width: 60, Height: 40, Data: d}, 0); err != nil {
			t.Fatal(err)
		}
	}
	path := createPost(t, s, tok, `{"markdown":"Two pictures.\n\n![a small one](/media/`+small+`)\n\n![a big one](/media/`+big+`)\n\n![elsewhere](https://other.example/x.jpg)"}`)
	flush(s)
	rec := f.only(t)
	emb := rec["embed"].(map[string]any)
	if emb["$type"] != "app.bsky.embed.images" {
		t.Fatalf("embed: %v", emb)
	}
	imgs := emb["images"].([]any)
	if len(imgs) != 2 || imgs[0].(map[string]any)["alt"] != "a small one" || imgs[1].(map[string]any)["alt"] != "a big one" {
		t.Errorf("images: %v", imgs)
	}
	if !strings.HasSuffix(rec["text"].(string), "http://"+alice+path) {
		t.Errorf("the link is not in the text: %q", rec["text"])
	}
	if len(f.blobs) != 2 || f.blobs[0] != len(sd) || f.blobs[1] > bskyMaxImage {
		t.Errorf("uploaded %v bytes (the big one was %d)", f.blobs, len(bd))
	}
}

func TestRepliesAndLikesComeBack(t *testing.T) {
	s, tok, _, f := crossposting(t)
	path := createPost(t, s, tok, `{"markdown":"Anyone there?"}`)
	flush(s)
	f.only(t)
	bob := fakeActor{"did:plc:bob", "bob.test", "Bob"}
	carol := fakeActor{"did:plc:carol", "carol.test", ""}
	f.mu.Lock()
	f.replies = []fakeReply{{bob, "3kbob", "Yes, *here*!\nSecond line"}, {fakeActor{"did:plc:alice", "alice.test", ""}, "3kself", "my own"}}
	f.likers = []fakeActor{carol, bob}
	f.mu.Unlock()
	flush(s) // the first look comes at once
	sp := s.space("alice")
	p, _ := sp.PostBySlug(1, strings.TrimPrefix(path, "/posts/"))
	rs, _ := sp.RepliesFor(p.ID, "pending")
	if len(rs) != 1 || rs[0].Author != "Bob (@bob.test)" || rs[0].Source != "https://bsky.app/profile/did:plc:bob/post/3kbob" ||
		!strings.Contains(rs[0].Markdown, `Yes, \*here\*!  `) || strings.Contains(rs[0].Markdown, "<") {
		t.Fatalf("replies: %+v", rs)
	}
	ls, _ := sp.LikesInFor(p.ID)
	if len(ls) != 2 || ls[0].Author != "@carol.test" {
		t.Errorf("likes: %+v", ls)
	}
	// the owner approves the reply, and later it is taken back on Bluesky together with one like
	sp.SetReplyStatus(1, rs[0].ID, "approved")
	f.mu.Lock()
	f.replies, f.likers = nil, []fakeActor{carol}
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
	if ls, _ := sp.LikesInFor(p.ID); len(ls) != 1 {
		t.Errorf("likes: %+v", ls)
	}
	// the copy is deleted on Bluesky: the looking stops
	f.mu.Lock()
	f.gone = true
	f.mu.Unlock()
	sp.RetryQueue(qid, 0, bskyPolls, "")
	flush(s)
	var done int
	sp.RawDBForTests().QueryRow(`SELECT done FROM wm_queue WHERE id=?`, qid).Scan(&done)
	if done != 1 {
		t.Error("it goes on looking for a post that is gone")
	}
}

func TestAChangedHandleDoesNotBreakIt(t *testing.T) {
	s, tok, cookie, f := crossposting(t)
	sp := s.space("alice")
	if a, _ := sp.XPostAccount(1, bluesky); a.DID != "did:plc:alice" || a.Identifier != "alice.test" {
		t.Fatalf("what was kept: %+v", a)
	}
	// the account is renamed on Bluesky: the old handle no longer signs in, the identity still does
	f.mu.Lock()
	f.handle = "alice.example.com"
	f.mu.Unlock()
	createPost(t, s, tok, `{"markdown":"after the rename"}`)
	flush(s)
	if f.count() != 1 {
		t.Fatal("the post did not go after the handle was changed")
	}
	if a, _ := sp.XPostAccount(1, bluesky); a.Identifier != "alice.example.com" || a.DID != "did:plc:alice" {
		t.Errorf("the handle is not brought up to date: %+v", a)
	}
	if p := send(s, "GET", alice, "/profile", cookie, nil); !strings.Contains(p.Body.String(), `value="alice.example.com"`) {
		t.Error("the profile shows the old handle")
	}
	// connecting again with the DID, and no password typed, works and shows the handle
	if w := send(s, "POST", alice, "/profile/bluesky", cookie, url.Values{"identifier": {"did:plc:alice"}, "server": {f.srv.URL}, "auto": {"1"}}); w.Code != 303 {
		t.Errorf("by DID: %d %s", w.Code, w.Body)
	}
	if a, _ := sp.XPostAccount(1, bluesky); a.Identifier != "alice.example.com" {
		t.Errorf("after: %+v", a)
	}
}

func TestAPictureFromAnotherSiteIsFetchedAndOneThatCannotBeSentIsSaidSo(t *testing.T) {
	s, tok, _, f := crossposting(t)
	good := jpegBytes(t, 120, 80, false)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/card.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			w.Write(good)
		case "/logo.svg":
			w.Header().Set("Content-Type", "image/svg+xml")
			w.Write([]byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer other.Close()
	createPost(t, s, tok, `{"markdown":"Two from elsewhere.\n\n![the card](`+other.URL+`/card.jpg)\n\n![a logo](`+other.URL+`/logo.svg)\n\n![gone](`+other.URL+`/nope.png)"}`)
	flush(s)
	rec := f.only(t)
	imgs := rec["embed"].(map[string]any)["images"].([]any)
	if len(imgs) != 1 || imgs[0].(map[string]any)["alt"] != "the card" || len(f.blobs) != 1 {
		t.Errorf("images %v, uploads %v", imgs, f.blobs)
	}
	a, _ := s.space("alice").XPostAccount(1, bluesky)
	if !strings.Contains(a.Note, "Left out: picture 2 (") || !strings.Contains(a.Note, "picture 3 (") || strings.Contains(a.Note, "picture 1") {
		t.Errorf("note: %q", a.Note)
	}
}
