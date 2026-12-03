package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hbroek/weft/internal/store"
)

// An unpublished post is its author's alone: it is in no page, feed, search or document of the site, and its
// address answers as an address with nothing at it.
func TestAnUnpublishedPostIsNowherePublic(t *testing.T) {
	s, tok := setup(t)
	s.cfg.ActivityPub = true
	cookie := ownerCookie(t, s, "alice")
	site := "http://" + alice

	if w := do(s, "POST", alice, "/api/posts", tok, `{"title":"Open","markdown":"Everyone may read this.","keywords":["shared"]}`); w.Code != 201 {
		t.Fatalf("post: %d %s", w.Code, w.Body)
	}

	sp, release, err := s.st.Space("alice")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	uid := sp.UID()
	if _, err := sp.APEnable(uid, site+"/"); err != nil {
		t.Fatal(err)
	}
	root := "http://elsewhere.example/a-post"
	p, err := sp.AddPost(store.NewPost{UserID: uid, Title: "Hushword", Markdown: "Hushword, not for others.",
		HTML: "<p>Hushword, not for others.</p>", Keywords: []string{"shared", "hushword"},
		InReplyTo: root, Root: root, Unpublished: true})
	if err != nil {
		t.Fatal(err)
	}
	path := "/posts/" + p.Slug

	get := func(path, accept, cookie string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", site+path, nil)
		if accept != "" {
			r.Header.Set("Accept", accept)
		}
		if cookie != "" {
			r.AddCookie(&http.Cookie{Name: cookieName, Value: cookie})
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}

	if body := get("/", "", cookie).Body.String(); !strings.Contains(body, `href="/compose"`) {
		t.Fatalf("the test is not signed in")
	}

	// The lists. The author's own browser gets the same ones: unpublished posts are not mixed in.
	// (An address that only repeats the search words back is not looked at for the word.)
	for _, who := range []string{"", cookie} {
		for _, path := range []string{"/", "/?keyword=shared", "/?keyword=hushword", "/feed.xml", "/feed.xml?keyword=shared",
			"/search?q=not+for+others", "/outbox?page=true", "/thread?url=" + url.QueryEscape(root), "/timeline"} {
			for _, accept := range []string{"", "text/markdown"} {
				if body := get(path, accept, who).Body.String(); strings.Contains(body, p.Slug) {
					t.Errorf("%s (%q, signed in %v) shows the unpublished post", path, accept, who != "")
				}
			}
		}
	}
	if body := get("/", "", "").Body.String(); !strings.Contains(body, "Everyone may read this.") {
		t.Errorf("the published post is gone from the home page")
	}

	// The post's own addresses.
	for _, accept := range []string{"", "text/markdown", "application/rss+xml", activityJSON} {
		if w := get(path, accept, ""); w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "Hushword") {
			t.Errorf("%s as %q: %d %s", path, accept, w.Code, w.Body)
		}
	}
	for _, sub := range []string{"/replies.xml", "/likes.xml"} {
		if w := get(path+sub, "", ""); w.Code != http.StatusNotFound {
			t.Errorf("%s: %d", sub, w.Code)
		}
	}
	if w := get("/liked-by?target="+url.QueryEscape(site+path), "", ""); strings.Contains(w.Body.String(), "Hushword") {
		t.Errorf("liked-by names it: %d", w.Code)
	}

	// The API lists no unpublished post, and without a token it reads, changes and removes none (what a token that may
	// post can do is in TestDraftsThroughTheAPI).
	if w := do(s, "GET", alice, "/api/posts", tok, ""); strings.Contains(w.Body.String(), "Hushword") {
		t.Errorf("the API lists it: %s", w.Body)
	}
	for _, c := range []struct{ method, path, body string }{
		{"GET", "/api/posts/" + p.Slug, ""}, {"GET", "/api/posts/" + itoa(p.ID), ""},
		{"PUT", "/api/posts/" + p.Slug, `{"markdown":"changed"}`}, {"PUT", path, "changed"},
		{"DELETE", "/api/posts/" + p.Slug, ""}, {"DELETE", path, ""},
	} {
		if w := do(s, c.method, alice, c.path, "", c.body); w.Code != http.StatusUnauthorized && w.Code != http.StatusNotFound {
			t.Errorf("%s %s without a token: %d %s", c.method, c.path, w.Code, w.Body)
		}
	}

	// Nobody can mention it.
	form := url.Values{"source": {"http://elsewhere.example/reply"}, "target": {site + path}}.Encode()
	r := httptest.NewRequest("POST", site+"/webmention", strings.NewReader(form))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusBadRequest {
		t.Errorf("webmention: %d %s", w.Code, w.Body)
	}

	// It is not counted, sent again or taken for part of a conversation, and it is still there for its author.
	if n := sp.PostCount(uid); n != 1 {
		t.Errorf("PostCount = %d", n)
	}
	if out, _ := sp.Outgoing(uid); len(out) != 0 {
		t.Errorf("Outgoing: %v", out)
	}
	if ps, _ := sp.PostsInThread(uid, root); len(ps) != 0 {
		t.Errorf("PostsInThread: %d", len(ps))
	}
	own, err := sp.OwnPostBySlug(uid, p.Slug)
	if err != nil || !own.Unpublished || own.Markdown != "Hushword, not for others." {
		t.Errorf("OwnPostBySlug: %+v %v", own, err)
	}
	if ps, err := sp.UnpublishedPosts(uid, 10); err != nil || len(ps) != 1 || ps[0].ID != p.ID {
		t.Errorf("UnpublishedPosts: %v %v", ps, err)
	}
}

// Saved from the editor, a post is seen and changed by its author only, and nothing is sent. Publishing asks first,
// and then sends what a new post sends, once.
func TestSavingPublishingAndDeletingAnUnpublishedPost(t *testing.T) {
	s, _ := setup(t)
	s.cfg.ActivityPub = true
	ck := ownerCookie(t, s, "alice")
	site := "http://" + host

	sp, release, err := s.st.Space("alice")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	uid := sp.UID()
	if _, err := sp.APEnable(uid, site+"/"); err != nil {
		t.Fatal(err)
	}
	if _, err := sp.APAddFollower(uid, store.APFollower{Actor: "https://far.example/users/bo", Inbox: "https://far.example/inbox"}); err != nil {
		t.Fatal(err)
	}
	queued := func() (n int) {
		for _, dir := range []string{store.QueueOut, store.QueueAP} {
			items, err := sp.DueQueue(dir, 100)
			if err != nil {
				t.Fatal(err)
			}
			n += len(items)
		}
		return n
	}
	get := func(path, cookie string) *httptest.ResponseRecorder { return form(s, "GET", path, cookie, nil, "") }
	post := func(path string, v url.Values) *httptest.ResponseRecorder { return form(s, "POST", path, ck, v, "") }

	if page := get("/compose", ck).Body.String(); !strings.Contains(page, "Save without publishing") || strings.Contains(page, `href="/unpublished"`) {
		t.Errorf("compose page before there is anything unpublished")
	}
	// a reply, so that publishing it also has a Webmention to send
	w := post("/compose", url.Values{"title": {"Later"}, "markdown": {"First words."}, "unpublished": {"1"},
		"reply_to": {site + "/posts/no-such-post"}, "ptitle": {"Theirs"}})
	path := w.Header().Get("Location")
	if w.Code != http.StatusSeeOther || !strings.HasPrefix(path, "/posts/later.") {
		t.Fatalf("save: %d %q %s", w.Code, path, w.Body)
	}
	if n := queued(); n != 0 {
		t.Errorf("saving queued %d to send", n)
	}

	view := get(path, ck)
	if body := view.Body.String(); view.Code != 200 || !strings.Contains(body, "Not published.") || !strings.Contains(body, "First words.") ||
		!strings.Contains(view.Header().Get("Cache-Control"), "no-store") {
		t.Errorf("the author's view: %d %v %s", view.Code, view.Header(), body)
	}
	for _, p := range []string{path, path + "/edit", path + "/publish", "/unpublished"} {
		if w := get(p, ""); w.Code == 200 || strings.Contains(w.Body.String(), "First words.") {
			t.Errorf("%s without signing in: %d", p, w.Code)
		}
	}
	if w := form(s, "POST", path+"/publish", "", nil, ""); w.Header().Get("Location") != "/login" {
		t.Errorf("publish without signing in: %d %v", w.Code, w.Header())
	}
	if w := form(s, "POST", path+"/publish", ck, nil, "http://elsewhere.example"); w.Code != http.StatusForbidden {
		t.Errorf("publish asked for by another site: %d", w.Code)
	}
	if body := get("/unpublished", ck).Body.String(); !strings.Contains(body, `href="`+path+`"`) || !strings.Contains(body, "Later") {
		t.Errorf("the list: %s", body)
	}
	if body := get("/compose", ck).Body.String(); !strings.Contains(body, "1 not published") {
		t.Errorf("compose page does not lead to the unpublished post")
	}

	// editing keeps it unpublished, and "Publish…" saves and then asks
	if body := get(path+"/edit", ck).Body.String(); !strings.Contains(body, "Edit unpublished post") || !strings.Contains(body, "Publish…") {
		t.Errorf("edit page: %s", body)
	}
	if w := post(path+"/edit", url.Values{"title": {"Later"}, "markdown": {"Second words."}}); w.Header().Get("Location") != path {
		t.Errorf("save: %d %v", w.Code, w.Header())
	}
	if w := post(path+"/edit", url.Values{"title": {"Later"}, "markdown": {"Last words."}, "publish": {"1"}}); w.Header().Get("Location") != path+"/publish" {
		t.Errorf("save and publish: %d %v", w.Code, w.Header())
	}
	if body := get(path+"/publish", ck).Body.String(); !strings.Contains(body, "Publish this post?") || !strings.Contains(body, "Last words.") {
		t.Errorf("the question: %s", body)
	}
	if n := queued(); n != 0 {
		t.Errorf("before the answer %d were queued", n)
	}
	if w := get(path, ""); w.Code != http.StatusNotFound {
		t.Errorf("public before the answer: %d", w.Code)
	}

	before := time.Now().Add(-time.Second)
	if w := post(path+"/publish", nil); w.Code != http.StatusSeeOther || w.Header().Get("Location") != path {
		t.Fatalf("publish: %d %s", w.Code, w.Body)
	}
	p, err := sp.PostBySlug(uid, strings.TrimPrefix(path, "/posts/"))
	if err != nil || p.Unpublished || p.Updated != nil || p.Created.Before(before.Truncate(time.Second)) {
		t.Fatalf("published: %+v %v", p, err)
	}
	if w := get(path, ""); w.Code != 200 || !strings.Contains(w.Body.String(), "Last words.") {
		t.Errorf("public page: %d", w.Code)
	}
	if body := get("/feed.xml", "").Body.String(); !strings.Contains(body, "Last words.") || strings.Contains(body, "Second words.") {
		t.Errorf("feed: %s", body)
	}
	s.apWG.Wait() // the page replied to is not a post on the fediverse, so only the Webmention goes
	if n := queued(); n != 1 || sp.APCreateCount(uid) != 0 {
		t.Errorf("publishing the reply queued %d, %d on the fediverse", n, sp.APCreateCount(uid))
	}

	// a post that is not a reply goes to the followers when it is published, once
	other := post("/compose", url.Values{"markdown": {"For the followers."}, "unpublished": {"1"}}).Header().Get("Location")
	if n := queued(); n != 1 || sp.APCreateCount(uid) != 0 {
		t.Errorf("saving a post queued: %d, %d on the fediverse", n, sp.APCreateCount(uid))
	}
	for i := 0; i < 2; i++ { // the second is a double click
		if w := post(other+"/publish", nil); w.Header().Get("Location") != other {
			t.Fatalf("publish: %d %s", w.Code, w.Body)
		}
	}
	sent := queued()
	if sent != 2 || sp.APCreateCount(uid) != 1 {
		t.Errorf("publishing queued %d, %d on the fediverse", sent, sp.APCreateCount(uid))
	}

	// one that is deleted instead leaves nothing: not even word that it was there, and nothing is sent
	w = post("/compose", url.Values{"markdown": {"Never mind."}, "unpublished": {"1"}})
	gone := w.Header().Get("Location")
	if w := post(gone+"/delete", nil); w.Header().Get("Location") != "/unpublished" {
		t.Errorf("delete: %d %v", w.Code, w.Header())
	}
	for _, who := range []string{"", ck} {
		if w := get(gone, who); w.Code != http.StatusNotFound {
			t.Errorf("after deleting it: %d", w.Code)
		}
	}
	if _, err := sp.OwnPostBySlug(uid, strings.TrimPrefix(gone, "/posts/")); err != store.ErrNotFound {
		t.Errorf("still stored: %v", err)
	}
	if n := queued(); n != sent {
		t.Errorf("deleting an unpublished post queued something: %d", n)
	}
}

// An app saves a post as a draft, edits it, reads it back and publishes it, with `publish` and nothing else: leaving
// the key out never publishes, and only a token that may post sees a draft.
func TestDraftsThroughTheAPI(t *testing.T) {
	s, tok := setup(t)
	s.cfg.OAuth = true
	s.cfg.ActivityPub = true
	sp, release, err := s.st.Space("alice")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	uid := sp.UID()
	if _, err := sp.APEnable(uid, "http://"+alice+"/"); err != nil {
		t.Fatal(err)
	}
	if _, err := sp.APAddFollower(uid, store.APFollower{Actor: "https://far.example/users/bo", Inbox: "https://far.example/inbox"}); err != nil {
		t.Fatal(err)
	}
	queued := func() (n int) {
		for _, dir := range []string{store.QueueOut, store.QueueAP} {
			items, _ := sp.DueQueue(dir, 100)
			n += len(items)
		}
		return n
	}
	reader, _ := s.st.AddOAuthClient(store.OAuthClient{Name: "Reader", RedirectURIs: []string{"https://app.example/cb"}})
	readTok := tokenWith(t, s, reader, "alice", "read")
	md := func(method, path, tk, doc string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://"+alice+path, strings.NewReader(doc))
		r.Header.Set("Authorization", "Bearer "+tk)
		r.Header.Set("Accept", "text/markdown")
		if doc != "" {
			r.Header.Set("Content-Type", "text/markdown")
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}

	// an unpublished post, by JSON
	w := do(s, "POST", alice, "/api/posts", tok, `{"title":"Later","markdown":"Not yet.","publish":false}`)
	if w.Code != 201 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	loc := strings.TrimPrefix(w.Header().Get("Location"), "http://"+alice)
	slug := strings.TrimPrefix(loc, "/posts/")
	if p, err := sp.OwnPostBySlug(uid, slug); err != nil || !p.Unpublished {
		t.Fatalf("the post is not a draft: %v", err)
	}
	if queued() != 0 {
		t.Errorf("something was sent for a draft")
	}
	if w := do(s, "GET", alice, loc, "", ""); w.Code != 404 {
		t.Errorf("a draft answers the public: %d", w.Code)
	}
	if w := md("GET", loc, "", ""); w.Code != 404 {
		t.Errorf("a draft is a document for anyone: %d", w.Code)
	}
	if w := md("GET", loc, readTok, ""); w.Code != 404 {
		t.Errorf("a token that may only read sees a draft: %d", w.Code)
	}
	if w := do(s, "GET", alice, "/api/posts/"+slug, readTok, ""); w.Code != 404 {
		t.Errorf("a read-only token gets a draft from the API: %d", w.Code)
	}

	// the owner's token: the document says published: false and has no pubDate
	doc := md("GET", loc, tok, "")
	if doc.Code != 200 || !strings.Contains(doc.Body.String(), "published: false\n") || strings.Contains(doc.Body.String(), "pubDate:") {
		t.Fatalf("document of a draft: %d %s", doc.Code, doc.Body)
	}
	if w := do(s, "GET", alice, "/api/posts/"+slug, tok, ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"publish":false`) {
		t.Errorf("JSON of a draft: %d %s", w.Code, w.Body)
	}

	// lists: the public list leaves it out, `unpublished=1` is for a token that may post
	if w := do(s, "GET", alice, "/api/posts", tok, ""); strings.Contains(w.Body.String(), slug) {
		t.Errorf("the list shows a draft: %s", w.Body)
	}
	if w := do(s, "GET", alice, "/api/posts?unpublished=1", readTok, ""); w.Code != 403 {
		t.Errorf("a read-only token lists the drafts: %d", w.Code)
	}
	if w := do(s, "GET", alice, "/api/posts?unpublished=1", tok, ""); w.Code != 200 || !strings.Contains(w.Body.String(), slug) {
		t.Errorf("drafts list: %d %s", w.Code, w.Body)
	}

	// saving the document back as it was read keeps it a draft, and so does leaving the key out
	edited := strings.Replace(doc.Body.String(), "Not yet.", "Not yet, but soon.", 1)
	if w := md("PUT", loc, tok, edited); w.Code != 200 {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
	if w := md("PUT", loc, tok, strings.Replace(edited, "published: false\n", "", 1)); w.Code != 200 {
		t.Fatalf("save without the key: %d %s", w.Code, w.Body)
	}
	if p, _ := sp.OwnPostBySlug(uid, slug); !p.Unpublished || !strings.Contains(p.Markdown, "soon") || queued() != 0 {
		t.Fatalf("a save published it, or lost the change: %+v, %d queued", p, queued())
	}
	if w := md("PUT", loc, tok, strings.Replace(edited, "published: false", "published: maybe", 1)); w.Code != 400 {
		t.Errorf("published: maybe: %d", w.Code)
	}

	// a file read from an older Weft has the date under this key: it is ignored, not taken for a yes
	if w := md("PUT", loc, tok, strings.Replace(edited, "published: false", "published: 2026-11-21T09:30:00Z", 1)); w.Code != 200 {
		t.Errorf("a date under published: %d %s", w.Code, w.Body)
	}
	if p, _ := sp.OwnPostBySlug(uid, slug); !p.Unpublished {
		t.Fatalf("a date published it")
	}
	// publishing: published: true, said so
	if w := md("PUT", loc, tok, strings.Replace(edited, "published: false", "published: true", 1)); w.Code != 200 {
		t.Fatalf("publish: %d %s", w.Code, w.Body)
	}
	if p, err := sp.PostBySlug(uid, slug); err != nil || p.Unpublished {
		t.Fatalf("not published: %v", err)
	}
	if queued() == 0 {
		t.Errorf("nothing was sent for the post that was published")
	}
	if d := md("GET", loc, tok, ""); !strings.Contains(d.Body.String(), "published: true\npubDate: ") || !strings.Contains(d.Body.String(), " GMT\n") {
		t.Errorf("document of a published post: %s", d.Body)
	}
	if w := do(s, "GET", alice, loc, "", ""); w.Code != 200 {
		t.Errorf("a published post answers %d", w.Code)
	}
	// and it stays published: no way back, and the same call again changes nothing
	if w := do(s, "PUT", alice, "/api/posts/"+slug, tok, `{"markdown":"x","publish":false}`); w.Code != 409 {
		t.Errorf("a published post made a draft: %d", w.Code)
	}
	if w := do(s, "PUT", alice, "/api/posts/"+slug, tok, `{"markdown":"Still here.","publish":true}`); w.Code != 200 {
		t.Errorf("publish: true on a published post: %d", w.Code)
	}

	// a draft can be deleted for good, and nothing is sent
	before := queued()
	w = do(s, "POST", alice, "/api/posts", tok, `{"markdown":"Never mind.","publish":false}`)
	loc2 := strings.TrimPrefix(w.Header().Get("Location"), "http://"+alice)
	if w := do(s, "DELETE", alice, "/api"+loc2, tok, ""); w.Code != 204 {
		t.Fatalf("delete: %d", w.Code)
	}
	if w := do(s, "GET", alice, "/api"+loc2, tok, ""); w.Code != 404 || queued() != before {
		t.Errorf("deleted draft: %d, %d queued after %d", w.Code, queued(), before)
	}
}
