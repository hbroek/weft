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

	"github.com/hbroek/weft/internal/img"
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
func (s *Server) bskySession(ctx context.Context, server, identifier, secret string) (did, handle, jwt string, err error) {
	status, b, err := s.bskyCall(ctx, server, "", "com.atproto.server.createSession", map[string]string{"identifier": identifier, "password": secret})
	if err != nil {
		return "", "", "", err
	}
	if status == http.StatusBadRequest || status == http.StatusUnauthorized {
		return "", "", "", &bskyAuthError{"Bluesky did not accept the handle and app password."}
	}
	if status != 200 {
		return "", "", "", fmt.Errorf("Bluesky answered %d to the sign-in", status)
	}
	var out struct{ DID, Handle, AccessJwt string }
	if err := json.Unmarshal(b, &out); err != nil || out.DID == "" || out.AccessJwt == "" {
		return "", "", "", fmt.Errorf("Bluesky's answer to the sign-in could not be read")
	}
	return out.DID, out.Handle, out.AccessJwt, nil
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

// textRules say how long a copy's text may be on a network, and how it counts.
type textRules struct {
	max   int              // the most characters
	bytes int              // the most bytes (0: no limit)
	cost  func(string) int // how many characters a text counts as
}

var bskyRules = textRules{max: bskyRunes, bytes: bskyBytes, cost: func(t string) int { return utf8.RuneCountInString(t) }}

func (r textRules) fits(t string) bool {
	return r.cost(t) <= r.max && (r.bytes == 0 || len(t) <= r.bytes)
}

// cut shortens t to fit in room characters, at a word end when there is one, and adds an ellipsis.
func (r textRules) cut(t string, room int) string {
	rs := []rune(t)
	for len(rs) > 0 && (r.cost(string(rs)) > room || (r.bytes > 0 && len(string(rs)) > r.bytes-room/10)) {
		rs = rs[:len(rs)-1]
	}
	out := string(rs)
	if i := strings.LastIndexAny(out, " \n"); i > len(out)/2 {
		out = out[:i]
	}
	return strings.TrimRight(out, " \n.,;:") + "…"
}

// bskyCut shortens t to at most room runes and the byte limit, at a word end when there is one, with an ellipsis.
func bskyCut(t string, room int) string { return bskyRules.cut(t, room) }

// bskyText is what the copy says on Bluesky; see crossText.
func bskyText(title, body, link string, withLink bool) string {
	return crossText(bskyRules, title, body, link, withLink)
}

// crossText is what a copy says. A titled post, one that does not fit, or one with pictures (which leave no room for a
// card) is the title and the start of its words with the link; a short one is its words as they are.
func crossText(r textRules, title, body, link string, withLink bool) string {
	whole := body
	if title != "" {
		whole = title
		if body != "" {
			whole += "\n\n" + body
		}
	}
	if title == "" && !withLink && r.fits(whole) {
		return whole
	}
	tail := "\n\n" + link
	room := r.max - r.cost(tail) - 1
	if room < 20 {
		return link
	}
	if r.cost(whole) <= room && (r.bytes == 0 || len(whole)+len(tail) <= r.bytes) {
		return strings.TrimSpace(whole + tail)
	}
	return r.cut(whole, room) + tail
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

// bskyPicture is a picture that has been uploaded to Bluesky.
type bskyPicture struct {
	Alt           string
	Blob          json.RawMessage
	Width, Height int
	URL           string // for Threads, which fetches the picture itself
}

// bskyRecord is the post as Bluesky keeps it: with pictures, they are what is under the text; without, a card for the
// link back.
func bskyRecord(p *store.Post, link string, pics []bskyPicture) map[string]any {
	body := bskyBody(p.HTML)
	title := strings.TrimSpace(p.Title)
	text := bskyText(title, body, link, len(pics) > 0)
	if title == "" {
		title = bskyCut(strings.Join(strings.Fields(body), " "), 60)
	}
	rec := map[string]any{
		"$type":     bskyPost,
		"text":      text,
		"createdAt": p.Created.UTC().Format("2006-01-02T15:04:05.000Z"),
	}
	if len(pics) > 0 {
		var imgs []map[string]any
		for _, pic := range pics {
			im := map[string]any{"alt": pic.Alt, "image": pic.Blob}
			if pic.Width > 0 && pic.Height > 0 {
				im["aspectRatio"] = map[string]int{"width": pic.Width, "height": pic.Height}
			}
			imgs = append(imgs, im)
		}
		rec["embed"] = map[string]any{"$type": "app.bsky.embed.images", "images": imgs}
	} else {
		rec["embed"] = map[string]any{
			"$type": "app.bsky.embed.external",
			"external": map[string]string{
				"uri": link, "title": title, "description": bskyCut(strings.Join(strings.Fields(body), " "), 280),
			},
		}
	}
	if f := bskyFacets(text); len(f) > 0 {
		rec["facets"] = f
	}
	return rec
}

// xpNetworks are the networks a post may be copied to: the editor's box for each, and the marker that says the form
// carried the choice.
var xpNetworks = []struct{ name, field, marker string }{
	{bluesky, "crosspost", "xpform"},
	{threads, "crosspost_threads", "xtform"},
}

// xpChoice keeps the author's choice for a post, from the editor's boxes "Send to Bluesky" and "Send to Threads" (or the
// API's "crosspost": false): a row with no address says "not this one". It speaks only when the request carried the
// choice (the marker), and a box that is not ticked is a no. It never undoes a copy that was made.
func (s *Server) xpChoice(r *http.Request, p *store.Post) {
	if !s.cfg.Crosspost {
		return
	}
	q := reqOf(r)
	for _, n := range s.xpOpen(r) {
		if r.FormValue(n.marker) != "1" {
			continue
		}
		c, err := q.sp.XPostCopy(q.host.ID, p.ID, n.name)
		switch {
		case r.FormValue(n.field) != "1" && err != nil:
			q.sp.XPostSetCopy(q.host.ID, p.ID, n.name, "", "skip")
		case r.FormValue(n.field) == "1" && err == nil && c.URI == "":
			q.sp.XPostDropCopy(q.host.ID, p.ID, n.name)
		}
	}
}

// crosspost queues the copy of a post on each network the account has connected (kind create), or the removal of its
// copies (kind delete).
func (s *Server) crosspost(r *http.Request, p *store.Post, kind string) {
	if !s.cfg.Crosspost {
		return
	}
	q := reqOf(r)
	id := strconv.FormatInt(p.ID, 10)
	queued := false
	for _, n := range s.xpOpen(r) {
		acct, err := q.sp.XPostAccount(q.host.ID, n.name)
		if err != nil {
			continue
		}
		switch kind {
		case "create":
			if _, err := q.sp.XPostCopy(q.host.ID, p.ID, n.name); err == nil { // sent, or kept off by its author
				continue
			}
			if !acct.Auto || p.InReplyTo != "" || p.Canonical != "" || p.Unpublished {
				continue
			}
			q.sp.Enqueue(store.QueueXP, q.host.ID, "create:"+id+":"+s.postURL(r, p.ID), n.name)
			queued = true
		case "delete":
			c, err := q.sp.XPostCopy(q.host.ID, p.ID, n.name)
			if err != nil {
				continue
			}
			if c.URI == "" { // it was kept off that network: nothing there to remove
				q.sp.XPostDropCopy(q.host.ID, p.ID, n.name)
				continue
			}
			q.sp.Enqueue(store.QueueXP, q.host.ID, "delete:"+id, n.name)
			queued = true
		}
	}
	if queued {
		s.kick()
	}
}

// sendCrosspost is one try of a queued job: a copy (create), the removal of a copy (delete) or a look at what has come
// back to a copy (poll). retry asks for another try; for a poll that is the next look, after delay, up to most times.
func (s *Server) sendCrosspost(ctx context.Context, sp *store.Space, it store.QueueItem) (note string, retry bool, delay time.Duration, most int64) {
	done := func(n string) (string, bool, time.Duration, int64) { return n, false, 0, 0 }
	later := func(n string) (string, bool, time.Duration, int64) { return n, true, 0, 0 }
	finish := func(n string, again bool) (string, bool, time.Duration, int64) {
		if u, err := sp.User(); err == nil {
			sp.XPostNote(u.ID, it.Target, n)
		}
		return n, again, 0, 0
	}
	if !s.cfg.Crosspost {
		return done("crossposting is off on this server")
	}
	u, err := sp.User()
	if err != nil {
		return done("unknown user")
	}
	acct, err := sp.XPostAccount(u.ID, it.Target)
	if err != nil || (it.Target != bluesky && it.Target != threads) {
		return done("no account to send to")
	}
	if it.Target == threads {
		return s.sendThreads(ctx, sp, u, acct, it)
	}
	server, err := bskyServerOf(acct.Server)
	if err != nil {
		return finish(err.Error(), false)
	}
	parts := strings.SplitN(it.Source, ":", 3)
	if len(parts) < 2 {
		return done("unknown job")
	}
	id, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return done("unknown job")
	}
	who := acct.Identifier
	if acct.DID != "" { // the identity, not the handle: it stays when the handle is changed
		who = acct.DID
	}
	did, handle, jwt, err := s.bskySession(ctx, server, who, acct.Secret)
	if err != nil {
		var ae *bskyAuthError
		if asAuth(err, &ae) {
			return finish(err.Error(), false)
		}
		return finish(err.Error(), true)
	}
	if handle != "" && handle != acct.Identifier && handle != "handle.invalid" { // the handle was changed on Bluesky: say what it is now
		sp.XPostHandle(u.ID, bluesky, handle)
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	switch parts[0] {
	case "create":
		if len(parts) < 3 {
			return done("unknown job")
		}
		if _, err := sp.XPostCopy(u.ID, id, bluesky); err == nil {
			return done("already sent")
		}
		p, err := sp.Post(u.ID, id)
		if err != nil || p.Deleted {
			return done("the post is gone")
		}
		pics, left, err := s.bskyPictures(ctx, sp, server, jwt, p, parts[2])
		if err != nil {
			return finish(err.Error(), true)
		}
		status, b, err := s.bskyCall(ctx, server, jwt, "com.atproto.repo.createRecord", map[string]any{"repo": did, "collection": bskyPost, "record": bskyRecord(p, parts[2], pics)})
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
			sp.Enqueue(store.QueueXP, u.ID, "poll:"+parts[1], bluesky) // and then look for what comes back to it
			n := "sent to Bluesky: " + out.URI
			if len(left) > 0 {
				n += ". Left out: " + strings.Join(left, "; ")
			}
			return finish(n, false)
		case status >= 500 || status == http.StatusTooManyRequests:
			return finish(fmt.Sprintf("Bluesky answered %d", status), true)
		default:
			return finish(fmt.Sprintf("Bluesky refused the post: %d %s", status, short(b)), false)
		}
	case "delete":
		c, err := sp.XPostCopy(u.ID, id, bluesky)
		if err != nil {
			return done("there is no copy")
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
			sp.RemoveRepliesFrom(id, bskyWeb)
			return finish("the copy on Bluesky was removed", false)
		case status >= 500 || status == http.StatusTooManyRequests:
			return finish(fmt.Sprintf("Bluesky answered %d", status), true)
		default:
			return finish(fmt.Sprintf("Bluesky refused the removal: %d %s", status, short(b)), false)
		}
	case "poll":
		c, err := sp.XPostCopy(u.ID, id, bluesky)
		if err != nil || c.URI == "" {
			return done("there is no copy to look at")
		}
		if p, err := sp.Post(u.ID, id); err != nil || p.Deleted {
			return done("the post is gone")
		}
		if err := s.bskyCollect(ctx, sp, u.ID, server, jwt, did, id, c.URI); err != nil {
			if err == errBskyGone {
				return done("the copy is no longer on Bluesky")
			}
			return later(err.Error())
		}
		return "looked for replies and likes", true, bskyPollDelay(it.Attempts), bskyPolls
	}
	return done("unknown job")
}

// bskyPolls is how many times a copy is looked at for replies and likes, and bskyPollDelay the wait before the next
// look: soon at first, when most of what comes comes, and then less and less, over about two weeks.
const bskyPolls = 24

func bskyPollDelay(attempts int64) time.Duration {
	steps := []time.Duration{10 * time.Minute, 20 * time.Minute, 30 * time.Minute, time.Hour, time.Hour, 2 * time.Hour, 2 * time.Hour, 4 * time.Hour, 4 * time.Hour, 6 * time.Hour}
	if int(attempts) < len(steps) {
		return steps[attempts]
	}
	return 12 * time.Hour
}

// ---- pictures ----

// bskyMaxImage is the most bytes Bluesky keeps of a picture.
const bskyMaxImage = 1_000_000

// bskyPictures uploads the pictures of the post (at most four, the most Bluesky shows) and returns them with their alt
// text. A picture that is kept on this site is used as it is; one that is somewhere else is fetched, as "Copy images"
// does. Each is made smaller when it is more than Bluesky keeps. A picture that cannot be sent is left out, and left
// is a sentence for each saying why, so that the author can see it.
func (s *Server) bskyPictures(ctx context.Context, sp *store.Space, server, jwt string, p *store.Post, link string) (out []bskyPicture, left []string, err error) {
	lu, err := url.Parse(link)
	if err != nil {
		return nil, nil, nil
	}
	_, images := federateHTML(p.HTML, lu.Scheme+"://"+lu.Host)
	for i, im := range images {
		if i == 4 {
			left = append(left, fmt.Sprintf("%d more pictures (Bluesky shows four)", len(images)-4))
			break
		}
		skip := func(why string) { left = append(left, fmt.Sprintf("picture %d (%s)", i+1, why)) }
		var data []byte
		var w, h int
		if u, err := url.Parse(im.URL); err == nil {
			if name, ok := strings.CutPrefix(u.Path, "/media/"); ok && mediaName.MatchString(name) { // a picture kept here: the same name is the same bytes
				if m, err := sp.Media(name); err == nil {
					data, w, h = m.Data, m.Width, m.Height
				}
			}
		}
		if data == nil { // somewhere else
			res, err := s.web.GetAs(ctx, im.URL, "image/jpeg,image/png,image/gif;q=0.9,*/*;q=0.1")
			if err != nil {
				skip("it could not be fetched: " + err.Error())
				continue
			}
			data = res.Body
		}
		mime := ""
		if len(data) > bskyMaxImage || w == 0 { // too big for Bluesky, or not yet checked: make it a clean picture of the right size
			for _, side := range []int{2000, 1600, 1200, 800} {
				res, err := img.Process(data, img.Compact, img.Limits{MaxBytes: bskyMaxImage, MaxInput: len(data) + 1, MaxPixels: 24_000_000, MaxSide: side})
				if err == nil {
					data, mime, w, h = res.Data, res.Mime, res.Width, res.Height
					break
				}
				if err == img.ErrUnsupported || err == img.ErrCorrupt {
					break
				}
			}
			if mime == "" {
				skip("it is not a picture Bluesky can take, or cannot be made small enough")
				continue
			}
		} else {
			mime = mimeOf(data)
		}
		req, err := http.NewRequestWithContext(ctx, "POST", server+"/xrpc/com.atproto.repo.uploadBlob", bytes.NewReader(data))
		if err != nil {
			return nil, nil, err
		}
		req.Header.Set("Content-Type", mime)
		req.Header.Set("Authorization", "Bearer "+jwt)
		req.Header.Set("User-Agent", "Weft/0.1 (+https://weftseed.com)")
		status, b, err := s.web.Do(req)
		if err != nil {
			return nil, nil, err
		}
		if status >= 500 || status == http.StatusTooManyRequests {
			return nil, nil, fmt.Errorf("Bluesky answered %d to a picture", status)
		}
		var up struct{ Blob json.RawMessage }
		if status != 200 || json.Unmarshal(b, &up) != nil || len(up.Blob) == 0 {
			skip(fmt.Sprintf("Bluesky refused it: %d %s", status, short(b)))
			continue
		}
		out = append(out, bskyPicture{Alt: im.Alt, Blob: up.Blob, Width: w, Height: h})
	}
	return out, left, nil
}

// mimeOf is the kind of a picture, from its first bytes.
func mimeOf(data []byte) string {
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG")):
		return "image/png"
	case bytes.HasPrefix(data, []byte("GIF8")):
		return "image/gif"
	}
	return "image/jpeg"
}

// ---- what comes back ----

const bskyWeb = "https://bsky.app/profile/"

var errBskyGone = fmt.Errorf("the post is not on Bluesky")

type bskyActor struct{ DID, Handle, DisplayName string }

func (a bskyActor) name() string {
	h := "@" + a.Handle
	if a.Handle == "" || a.Handle == "handle.invalid" {
		h = a.DID
	}
	if n := strings.TrimSpace(a.DisplayName); n != "" {
		return n + " (" + h + ")"
	}
	return h
}

// bskyGet asks the server a question.
func (s *Server) bskyGet(ctx context.Context, server, jwt, method string, q url.Values) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", server+"/xrpc/"+method+"?"+q.Encode(), nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("User-Agent", "Weft/0.1 (+https://weftseed.com)")
	return s.web.Do(req)
}

// bskyCollect brings in the replies and likes that the copy of a post has on Bluesky. A reply waits for the owner's
// approval, like one from the fediverse; a like is a like. What was taken back on Bluesky is taken back here. Only
// what answers the copy itself is read, not replies to replies.
func (s *Server) bskyCollect(ctx context.Context, sp *store.Space, uid int64, server, jwt, did string, postID int64, uri string) error {
	status, b, err := s.bskyGet(ctx, server, jwt, "app.bsky.feed.getPostThread", url.Values{"uri": {uri}, "depth": {"1"}, "parentHeight": {"0"}})
	if err != nil {
		return err
	}
	if status == http.StatusBadRequest || status == http.StatusNotFound {
		return errBskyGone
	}
	if status != 200 {
		return fmt.Errorf("Bluesky answered %d", status)
	}
	var th struct {
		Thread struct {
			Replies []struct {
				Post struct {
					URI    string
					Author bskyActor
					Record struct {
						Type      string `json:"$type"`
						Text      string
						CreatedAt string
						Reply     struct{ Parent struct{ URI string } }
					}
				}
			}
		}
	}
	if json.Unmarshal(b, &th) != nil {
		return fmt.Errorf("Bluesky's answer could not be read")
	}
	seen := map[string]bool{}
	for _, rp := range th.Thread.Replies {
		post := rp.Post
		_, rkey := atParts2(post.URI)
		if post.URI == "" || rkey == "" || post.Record.Type != bskyPost || post.Record.Reply.Parent.URI != uri || post.Author.DID == did || post.Author.DID == "" {
			continue
		}
		text := strings.TrimSpace(post.Record.Text)
		if text == "" {
			continue
		}
		if r := []rune(text); len(r) > maxReplyRunes {
			text = string(r[:maxReplyRunes])
		}
		source := bskyWeb + post.Author.DID + "/post/" + rkey
		seen[source] = true
		_, perr := sp.ReplyBySource(postID, source)
		if perr != nil && sp.PendingReplyCount(uid) >= maxPendingReply {
			continue
		}
		md := strings.ReplaceAll(mdSpecial.Replace(text), "\n", "  \n")
		sp.UpsertReply(store.Reply{PostID: postID, Source: source, Author: post.Author.name(), Text: text, Markdown: md,
			Published: parseTime(post.Record.CreatedAt, time.Now()), Status: store.StatusPending})
	}
	for _, st := range []string{store.StatusPending, store.StatusApproved} {
		old, _ := sp.RepliesFor(postID, st)
		for _, r := range old {
			if strings.HasPrefix(r.Source, bskyWeb) && !seen[r.Source] {
				sp.DeleteReply(postID, r.Source)
			}
		}
	}

	// the likes, up to three pages of a hundred
	likers := map[string]bool{}
	cursor, complete := "", false
	for page := 0; page < 3; page++ {
		q := url.Values{"uri": {uri}, "limit": {"100"}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		status, b, err := s.bskyGet(ctx, server, jwt, "app.bsky.feed.getLikes", q)
		if err != nil || status != 200 {
			return err // the likes are left as they were
		}
		var lk struct {
			Cursor string
			Likes  []struct{ Actor bskyActor }
		}
		if json.Unmarshal(b, &lk) != nil {
			return fmt.Errorf("Bluesky's answer could not be read")
		}
		for _, l := range lk.Likes {
			if l.Actor.DID == "" || l.Actor.DID == did {
				continue
			}
			source := bskyWeb + l.Actor.DID
			likers[source] = true
			sp.UpsertLikeIn(store.LikeIn{PostID: postID, Source: source, Author: l.Actor.name()})
		}
		if lk.Cursor == "" || len(lk.Likes) == 0 {
			complete = true
			break
		}
		cursor = lk.Cursor
	}
	if complete { // a like that is no longer there was taken back
		old, _ := sp.LikesInFor(postID)
		for _, l := range old {
			if strings.HasPrefix(l.Source, bskyWeb) && !likers[l.Source] {
				sp.DeleteLikeIn(postID, l.Source)
			}
		}
	}
	return nil
}

// atParts2 splits at://did/collection/rkey of any collection.
func atParts2(uri string) (repo, rkey string) {
	rest, ok := strings.CutPrefix(uri, "at://")
	if !ok {
		return "", ""
	}
	p := strings.Split(rest, "/")
	if len(p) != 3 {
		return "", ""
	}
	return p[0], p[2]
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
	if secret == "" && oerr == nil && (old.Identifier == ident || old.DID == ident) && old.Server == server {
		secret = old.Secret // nothing was typed: the one kept is still the one
	}
	if ident == "" || secret == "" || strings.ContainsAny(ident, " \t\r\n") {
		fail("Give your Bluesky handle and an app password. Make the password on Bluesky, under Settings, Privacy and Security, App Passwords.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	did, handle, _, err := s.bskySession(ctx, server, ident, secret)
	if err != nil {
		fail(err.Error())
		return
	}
	if handle != "" && handle != "handle.invalid" {
		ident = handle // the name Bluesky knows the account by now, whatever was typed (a DID, say)
	}
	if err := q.sp.XPostSave(q.host.ID, store.XAccount{Network: bluesky, Server: server, Identifier: ident, DID: did, Secret: secret, Auto: r.FormValue("auto") == "1"}); err != nil {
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
