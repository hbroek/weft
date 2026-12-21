package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hbroek/weft/internal/store"
)

// Crossposting to Bluesky. The post stays here and is the original; a copy goes to the account's Bluesky profile with
// a link back, the way a blog is syndicated. What goes: new posts that are not replies and not reposts, when the
// account has it on and the operator allows it (-crosspost). A short post goes whole, with the link on a card under
// it; a long one is cut, with the link in its text. A removal here removes the copy. An edit does not reach the copy,
// because Bluesky has no edit. The account signs in with an app password, which its holder made for this and can
// revoke on Bluesky.

const (
	bluesky       = "bluesky"
	blueskyServer = "https://bsky.social"
	bskyRunes     = 300  // the most characters Bluesky takes in a post (it counts graphemes; runes are never fewer)
	bskyBytes     = 3000 // and the most bytes
	bskyPost      = "app.bsky.feed.post"
)

// bskyServerOf is the address of the account's server: bsky.social unless another is given. A password goes there, so
// it must be https; plain http is for a server on this computer only.
func bskyServerOf(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return blueskyServer, nil
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return "", fmt.Errorf("That is not a server address.")
	}
	host := u.Hostname()
	local := host == "localhost" || host == "127.0.0.1" || host == "::1" || strings.HasSuffix(host, ".localhost")
	if u.Scheme != "https" && !(u.Scheme == "http" && local) {
		return "", fmt.Errorf("The server address must start with https://.")
	}
	return u.Scheme + "://" + u.Host, nil
}

type bskyAuthError struct{ msg string }

func (e *bskyAuthError) Error() string { return e.msg }

// bskyCall sends one JSON request to the server and returns the status and the answer.
func (s *Server) bskyCall(ctx context.Context, server, jwt, method string, body any) (int, []byte, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", server+"/xrpc/"+method, bytes.NewReader(b))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Weft/0.1 (+https://weftseed.com)")
	if jwt != "" {
		req.Header.Set("Authorization", "Bearer "+jwt)
	}
	return s.web.Do(req)
}

// bskySession signs in with the app password and returns the account's DID and a token for this use.
func (s *Server) bskySession(ctx context.Context, server, identifier, secret string) (did, jwt string, err error) {
	status, b, err := s.bskyCall(ctx, server, "", "com.atproto.server.createSession", map[string]string{"identifier": identifier, "password": secret})
	if err != nil {
		return "", "", err
	}
	if status == http.StatusBadRequest || status == http.StatusUnauthorized {
		return "", "", &bskyAuthError{"Bluesky did not accept the handle and app password."}
	}
	if status != 200 {
		return "", "", fmt.Errorf("Bluesky answered %d to the sign-in", status)
	}
	var out struct{ DID, AccessJwt string }
	if err := json.Unmarshal(b, &out); err != nil || out.DID == "" || out.AccessJwt == "" {
		return "", "", fmt.Errorf("Bluesky's answer to the sign-in could not be read")
	}
	return out.DID, out.AccessJwt, nil
}

var (
	bskyURL   = regexp.MustCompile(`https?://[^\s]+`)
	bskyBlank = regexp.MustCompile(`\n{3,}`)
	bskyLine  = regexp.MustCompile(`[ \t]+`)
)

// bskyBody is the text of a post's HTML, with its paragraphs kept.
func bskyBody(markup string) string {
	t := htmlTag.ReplaceAllString(blockTag.ReplaceAllString(markup, "\n\n"), "")
	t = strings.ReplaceAll(unescape(t), "\r", "")
	lines := strings.Split(t, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSpace(bskyLine.ReplaceAllString(l, " "))
	}
	return strings.TrimSpace(bskyBlank.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
}

func unescape(s string) string {
	return strings.NewReplacer("&amp;", "&", "&lt;", "<", "&gt;", ">", "&quot;", `"`, "&#39;", "'", "&nbsp;", " ").Replace(s)
}

func bskyFits(t string) bool { return utf8.RuneCountInString(t) <= bskyRunes && len(t) <= bskyBytes }

// bskyCut shortens t to at most max runes and bskyBytes bytes (less room), at a word end when there is one, and adds an
// ellipsis.
func bskyCut(t string, room int) string {
	r := []rune(t)
	if len(r) > room {
		r = r[:room]
	}
	for len(string(r)) > bskyBytes-room/10 && len(r) > 0 {
		r = r[:len(r)-1]
	}
	out := string(r)
	if i := strings.LastIndexAny(out, " \n"); i > len(out)/2 {
		out = out[:i]
	}
	return strings.TrimRight(out, " \n.,;:") + "…"
}

// bskyText is what the copy says. A titled post, or one that does not fit, is the title and the start of its words
// with the link; a short one is its words as they are.
func bskyText(title, body, link string) string {
	whole := body
	if title != "" {
		whole = title
		if body != "" {
			whole += "\n\n" + body
		}
	}
	if title == "" && bskyFits(whole) {
		return whole
	}
	tail := "\n\n" + link
	room := bskyRunes - utf8.RuneCountInString(tail) - 1
	if room < 20 {
		return link
	}
	if utf8.RuneCountInString(whole) <= room && len(whole)+len(tail) <= bskyBytes {
		return whole + tail
	}
	return bskyCut(whole, room) + tail
}

// bskyFacets marks the addresses in the text as links, by their place in bytes, which is how Bluesky counts.
func bskyFacets(text string) []map[string]any {
	var out []map[string]any
	for _, m := range bskyURL.FindAllStringIndex(text, -1) {
		end := m[1]
		for end > m[0] && strings.ContainsRune(".,;:!?)]'\"", rune(text[end-1])) {
			end--
		}
		out = append(out, map[string]any{
			"index":    map[string]int{"byteStart": m[0], "byteEnd": end},
			"features": []map[string]string{{"$type": "app.bsky.richtext.facet#link", "uri": text[m[0]:end]}},
		})
	}
	return out
}

// bskyRecord is the post as Bluesky keeps it.
func bskyRecord(p *store.Post, link string) map[string]any {
	body := bskyBody(p.HTML)
	text := bskyText(strings.TrimSpace(p.Title), body, link)
	title := strings.TrimSpace(p.Title)
	if title == "" {
		title = bskyCut(strings.Join(strings.Fields(body), " "), 60)
	}
	rec := map[string]any{
		"$type":     bskyPost,
		"text":      text,
		"createdAt": p.Created.UTC().Format("2006-01-02T15:04:05.000Z"),
		"embed": map[string]any{
			"$type": "app.bsky.embed.external",
			"external": map[string]string{
				"uri": link, "title": title, "description": bskyCut(strings.Join(strings.Fields(body), " "), 280),
			},
		},
	}
	if f := bskyFacets(text); len(f) > 0 {
		rec["facets"] = f
	}
	return rec
}

// crosspost queues the copy of a post (kind create), or the removal of its copy (kind delete).
func (s *Server) crosspost(r *http.Request, p *store.Post, kind string) {
	if !s.cfg.Crosspost {
		return
	}
	q := reqOf(r)
	acct, err := q.sp.XPostAccount(q.host.ID, bluesky)
	if err != nil {
		return
	}
	id := strconv.FormatInt(p.ID, 10)
	switch kind {
	case "create":
		if !acct.Auto || p.InReplyTo != "" || p.Canonical != "" || p.Unpublished || r.FormValue("crosspost") == "0" {
			return
		}
		q.sp.Enqueue(store.QueueXP, q.host.ID, "create:"+id+":"+s.postURL(r, p.ID), bluesky)
	case "delete":
		if _, err := q.sp.XPostCopy(q.host.ID, p.ID, bluesky); err != nil {
			return
		}
		q.sp.Enqueue(store.QueueXP, q.host.ID, "delete:"+id, bluesky)
	}
	s.kick()
}

// sendCrosspost is one try of a queued copy or removal. retry asks for another.
func (s *Server) sendCrosspost(ctx context.Context, sp *store.Space, it store.QueueItem) (note string, retry bool) {
	finish := func(n string, again bool) (string, bool) {
		if u, err := sp.User(); err == nil {
			sp.XPostNote(u.ID, bluesky, n)
		}
		return n, again
	}
	if !s.cfg.Crosspost {
		return "crossposting is off on this server", false
	}
	u, err := sp.User()
	if err != nil {
		return "unknown user", false
	}
	acct, err := sp.XPostAccount(u.ID, it.Target)
	if err != nil || it.Target != bluesky {
		return "no account to send to", false
	}
	server, err := bskyServerOf(acct.Server)
	if err != nil {
		return finish(err.Error(), false)
	}
	parts := strings.SplitN(it.Source, ":", 3)
	if len(parts) < 2 {
		return "unknown job", false
	}
	id, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return "unknown job", false
	}
	did, jwt, err := s.bskySession(ctx, server, acct.Identifier, acct.Secret)
	if err != nil {
		var ae *bskyAuthError
		if asAuth(err, &ae) {
			return finish(err.Error(), false)
		}
		return finish(err.Error(), true)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	switch parts[0] {
	case "create":
		if len(parts) < 3 {
			return "unknown job", false
		}
		if _, err := sp.XPostCopy(u.ID, id, bluesky); err == nil {
			return "already sent", false
		}
		p, err := sp.Post(u.ID, id)
		if err != nil || p.Deleted {
			return "the post is gone", false
		}
		status, b, err := s.bskyCall(ctx, server, jwt, "com.atproto.repo.createRecord", map[string]any{"repo": did, "collection": bskyPost, "record": bskyRecord(p, parts[2])})
		if err != nil {
			return finish(err.Error(), true)
		}
		switch {
		case status == 200:
			var out struct{ URI, CID string }
			if json.Unmarshal(b, &out) != nil || out.URI == "" {
				return finish("Bluesky took the post, but its answer could not be read", false)
			}
			sp.XPostSetCopy(u.ID, id, bluesky, out.URI, out.CID)
			return finish("sent to Bluesky: "+out.URI, false)
		case status >= 500 || status == http.StatusTooManyRequests:
			return finish(fmt.Sprintf("Bluesky answered %d", status), true)
		default:
			return finish(fmt.Sprintf("Bluesky refused the post: %d %s", status, short(b)), false)
		}
	case "delete":
		c, err := sp.XPostCopy(u.ID, id, bluesky)
		if err != nil {
			return "there is no copy", false
		}
		repo, rkey := atParts(c.URI)
		if repo != did || rkey == "" { // the copy was made under another Bluesky account than the one signed in now
			sp.XPostDropCopy(u.ID, id, bluesky)
			return finish("the copy is on another Bluesky account; it was left there", false)
		}
		status, b, err := s.bskyCall(ctx, server, jwt, "com.atproto.repo.deleteRecord", map[string]any{"repo": did, "collection": bskyPost, "rkey": rkey})
		if err != nil {
			return finish(err.Error(), true)
		}
		switch {
		case status == 200:
			sp.XPostDropCopy(u.ID, id, bluesky)
			return finish("the copy on Bluesky was removed", false)
		case status >= 500 || status == http.StatusTooManyRequests:
			return finish(fmt.Sprintf("Bluesky answered %d", status), true)
		default:
			return finish(fmt.Sprintf("Bluesky refused the removal: %d %s", status, short(b)), false)
		}
	}
	return "unknown job", false
}

func asAuth(err error, target **bskyAuthError) bool {
	if e, ok := err.(*bskyAuthError); ok {
		*target = e
		return true
	}
	return false
}

// atParts splits at://did/collection/rkey into the repo and the record key.
func atParts(uri string) (repo, rkey string) {
	rest, ok := strings.CutPrefix(uri, "at://")
	if !ok {
		return "", ""
	}
	p := strings.Split(rest, "/")
	if len(p) != 3 || p[1] != bskyPost {
		return "", ""
	}
	return p[0], p[2]
}

func short(b []byte) string {
	t := strings.Join(strings.Fields(string(b)), " ")
	if len(t) > 200 {
		t = t[:200]
	}
	return t
}

// ---- the profile ----

type xpView struct {
	Set        bool
	Identifier string
	Server     string
	Auto       bool
	Note       string
}

func (s *Server) xpView(q *req) *xpView {
	if !s.cfg.Crosspost {
		return nil
	}
	v := &xpView{Auto: true}
	if a, err := q.sp.XPostAccount(q.host.ID, bluesky); err == nil {
		v.Set, v.Identifier, v.Auto, v.Note = true, a.Identifier, a.Auto, a.Note
		if a.Server != blueskyServer {
			v.Server = a.Server
		}
	}
	return v
}

// xpSave stores the Bluesky handle and app password after signing in with them once, so a wrong one is found now.
func (s *Server) xpSave(w http.ResponseWriter, r *http.Request, q *req) {
	if !s.cfg.Crosspost {
		http.NotFound(w, r)
		return
	}
	if !s.requireOwner(w, r, q) {
		return
	}
	fail := func(msg string) {
		s.renderProfile(w, r, q, http.StatusBadRequest, msg, q.host.Display, q.host.Bio, q.host.Avatar)
	}
	ident := strings.TrimPrefix(strings.TrimSpace(r.FormValue("identifier")), "@")
	secret := strings.TrimSpace(r.FormValue("secret"))
	server, err := bskyServerOf(r.FormValue("server"))
	if err != nil {
		fail(err.Error())
		return
	}
	old, oerr := q.sp.XPostAccount(q.host.ID, bluesky)
	if secret == "" && oerr == nil && old.Identifier == ident && old.Server == server {
		secret = old.Secret // nothing was typed: the one kept is still the one
	}
	if ident == "" || secret == "" || strings.ContainsAny(ident, " \t\r\n") {
		fail("Give your Bluesky handle and an app password. Make the password on Bluesky, under Settings, Privacy and Security, App Passwords.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if _, _, err := s.bskySession(ctx, server, ident, secret); err != nil {
		fail(err.Error())
		return
	}
	if err := q.sp.XPostSave(q.host.ID, store.XAccount{Network: bluesky, Server: server, Identifier: ident, Secret: secret, Auto: r.FormValue("auto") == "1"}); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	http.Redirect(w, r, "/profile#bluesky", http.StatusSeeOther)
}

// xpRemove forgets the handle and the app password. Copies already on Bluesky stay there.
func (s *Server) xpRemove(w http.ResponseWriter, r *http.Request, q *req) {
	if !s.cfg.Crosspost {
		http.NotFound(w, r)
		return
	}
	if !s.requireOwner(w, r, q) {
		return
	}
	q.sp.XPostRemove(q.host.ID, bluesky)
	http.Redirect(w, r, "/profile#bluesky", http.StatusSeeOther)
}
