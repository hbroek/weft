package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/hbroek/weft/internal/feed"
	"github.com/hbroek/weft/internal/img"
	"github.com/hbroek/weft/internal/md"
	"github.com/hbroek/weft/internal/store"
)

const cookieName = "weft_session"

func (s *Server) loginForm(w http.ResponseWriter, r *http.Request, q *req) {
	next := safeNext(r.FormValue("next"))
	if q.owner && next != "" { // already signed in: go where the sign-in was for
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	d := s.data(r, q, "Log in")
	d.Next = next
	s.show(w, "login", http.StatusOK, d)
}

// safeNext is the page a sign-in was for, if it can be trusted: a path on this host and nothing else, so that
// "?next=" can never send a person to another site (//evil.example, /\evil.example, https://evil.example).
func safeNext(v string) string {
	if v == "" || len(v) > 2000 || v[0] != '/' || strings.HasPrefix(v, "//") || strings.ContainsAny(v, "\\\x00\r\n\t") {
		return ""
	}
	u, err := url.Parse(v)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || !strings.HasPrefix(u.Path, "/") {
		return ""
	}
	return v
}

// guessBlocked reports whether too many wrong passwords have been tried for this user from this address, and
// if so has the caller answer 429 with the time to wait. It answers whether the password is right or not.
func (s *Server) guessBlocked(w http.ResponseWriter, r *http.Request, q *req) (bool, time.Duration) {
	if s.lim == nil {
		return false, 0
	}
	blocked, wait := s.lim.logins.blocked(q.host.Name, s.clientIP(r))
	if blocked {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
	}
	return blocked, wait
}

// guessed records the outcome of a password check for the limit above.
func (s *Server) guessed(r *http.Request, q *req, right bool) {
	if s.lim == nil {
		return
	}
	if right {
		s.lim.logins.ok(q.host.Name, s.clientIP(r))
	} else {
		s.lim.logins.fail(q.host.Name, s.clientIP(r))
	}
}

func waitText(wait time.Duration) string {
	if wait >= time.Minute {
		return strconv.Itoa(int(math.Ceil(wait.Minutes()))) + " minutes"
	}
	return "a minute"
}

func (s *Server) login(w http.ResponseWriter, r *http.Request, q *req) {
	if blocked, wait := s.guessBlocked(w, r, q); blocked {
		d := s.data(r, q, "Log in")
		d.Next = safeNext(r.FormValue("next"))
		d.Error = "Too many wrong passwords. Try again in " + waitText(wait) + "."
		s.show(w, "login", http.StatusTooManyRequests, d)
		return
	}
	u, err := q.sp.CheckPassword(r.FormValue("password"))
	s.guessed(r, q, err == nil)
	if err != nil {
		d := s.data(r, q, "Log in")
		d.Next = safeNext(r.FormValue("next"))
		d.Error = "Wrong password."
		s.show(w, "login", http.StatusUnauthorized, d)
		return
	}
	tok, err := q.sp.CreateSession(u.ID)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: tok, Path: "/", HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: s.cfg.Scheme == "https", MaxAge: int(store.SessionTTL.Seconds())})
	if q.sp.MustChangePassword() { // a temporary password opens only the page that replaces it
		http.Redirect(w, r, "/password", http.StatusSeeOther)
		return
	}
	if next := safeNext(r.FormValue("next")); next != "" {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// openWithTemporaryPassword reports whether the path is one a user with a temporary password may use: the page that
// changes it, signing in and out, and the API, which has its own token.
func openWithTemporaryPassword(path string) bool {
	switch path {
	case "/password", "/login", "/logout":
		return true
	}
	return strings.HasPrefix(path, "/api/") || strings.HasPrefix(path, "/static/")
}

// passwordForm shows the form that replaces the password. It is the only page open to someone who signed in
// with a temporary one, and is offered to anyone else from the profile page.
func (s *Server) passwordForm(w http.ResponseWriter, r *http.Request, q *req) {
	if !s.requireOwner(w, r, q) {
		return
	}
	s.showPassword(w, r, q, http.StatusOK, "")
}

func (s *Server) showPassword(w http.ResponseWriter, r *http.Request, q *req, status int, msg string) {
	d := s.data(r, q, "Password")
	d.Forced, d.Error = q.sp.MustChangePassword(), msg
	s.show(w, "password", status, d)
}

// password changes the owner's password: the old one is asked for, the new one typed twice. It ends the other
// sessions, and clears the mark of a temporary password.
func (s *Server) password(w http.ResponseWriter, r *http.Request, q *req) {
	if !s.requireOwner(w, r, q) {
		return
	}
	if blocked, wait := s.guessBlocked(w, r, q); blocked {
		s.showPassword(w, r, q, http.StatusTooManyRequests, "Too many wrong passwords. Try again in "+waitText(wait)+".")
		return
	}
	forced := q.sp.MustChangePassword()
	cur, next, again := r.FormValue("current"), r.FormValue("new"), r.FormValue("again")
	var keep string
	if c, err := r.Cookie(cookieName); err == nil {
		keep = c.Value
	}
	if next != again {
		s.showPassword(w, r, q, http.StatusBadRequest, "The two new passwords are not the same.")
		return
	}
	err := q.sp.ChangePassword(cur, next, keep)
	if err == nil || errors.Is(err, store.ErrBadLogin) { // only a wrong current password is a guess
		s.guessed(r, q, err == nil)
	}
	switch {
	case err == nil:
		if err := s.st.RevokeOAuthGrants(q.host.Name); err != nil { // a new password ends what apps were allowed under the old one
			log.Printf("ending the connected apps of %s after a password change: %v", q.host.Name, err)
		}
		if forced {
			http.Redirect(w, r, "/", http.StatusSeeOther)
		} else {
			http.Redirect(w, r, "/profile", http.StatusSeeOther)
		}
	case errors.Is(err, store.ErrBadLogin):
		msg := "The current password is not right."
		if forced {
			msg = "The temporary password is not right."
		}
		s.showPassword(w, r, q, http.StatusBadRequest, msg)
	case errors.Is(err, store.ErrWeakPassword):
		s.showPassword(w, r, q, http.StatusBadRequest, "The new password must be at least 8 characters.")
	case errors.Is(err, store.ErrSamePassword):
		s.showPassword(w, r, q, http.StatusBadRequest, "The new password must be different from the old one.")
	default:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request, q *req) {
	if c, err := r.Cookie(cookieName); err == nil {
		q.sp.DeleteSession(c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Path: "/", MaxAge: -1})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// requireOwner redirects visitors who are not logged in as the host user.
func (s *Server) requireOwner(w http.ResponseWriter, r *http.Request, q *req) bool {
	if !q.owner {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	}
	return q.owner
}

func (s *Server) editor(w http.ResponseWriter, r *http.Request, q *req, status int, heading, action, button, del, title, markdown string, keywords []string, errMsg string, tweak ...func(*pageData)) {
	d := s.data(r, q, heading)
	d.ReplyTo, d.ReplyFeed = httpURL(r.FormValue("reply_to")), httpURL(r.FormValue("reply_feed"))
	d.ImageMax, d.ImageMaxCompact = s.limitFor(img.Original), s.limitFor(img.Compact)
	d.Back = timelineBack(r.FormValue("back"))
	d.Cheat = &cheats
	d.PInfo = parentFromForm(r)
	if d.ReplyTo != "" {
		d.Parent = newParentCard(d.ReplyTo, d.PInfo)
	}
	d.Heading, d.Action, d.Button, d.Delete, d.Error = heading, action, button, del, errMsg
	if d.NewPost = action == "/compose"; d.NewPost {
		if ps, err := q.sp.UnpublishedPosts(q.host.ID, maxUnpublished); err == nil {
			d.UnpublishedCount = len(ps)
		}
	}
	if s.cfg.Crosspost && d.ReplyTo == "" {
		if a, err := q.sp.XPostAccount(q.host.ID, bluesky); err == nil && a.Auto {
			d.XPOffer = true
			d.XPSend = r.FormValue("xpform") != "1" || r.FormValue("crosspost") == "1" // ticked, unless the form that is shown again had it cleared
		}
		if a, err := q.sp.XPostAccount(q.host.ID, threads); err == nil && a.Auto && s.threadsOpen(r) {
			d.XTOffer = true
			d.XTSend = r.FormValue("xtform") != "1" || r.FormValue("crosspost_threads") == "1"
		}
	}
	d.Form.Title, d.Form.Markdown, d.Form.Keywords = title, markdown, feed.JoinKeywords(keywords)
	d.PreviewKeywords = keywords
	if strings.TrimSpace(markdown) != "" {
		if h, err := md.Render(markdown); err == nil {
			d.Preview = template.HTML(h) // goldmark safe mode: raw HTML dropped, dangerous URLs removed
		}
	}
	for _, f := range tweak {
		if f != nil {
			f(&d)
		}
	}
	if del == "" && d.Form.Slug == "" { // a new post: suggest the words of its address, which the author may reword
		d.Form.Slug, d.SlugAuto = store.SlugBase(title, markdown), true
	}
	// the advanced fields are folded away unless they hold something: a title or keywords (from the
	// bookmarklet, an edit or a form sent back with a message) or an address the author wrote
	d.Advanced = d.Form.Title != "" || d.Form.Keywords != "" || d.Form.Canonical != "" || (del == "" && !d.SlugAuto && d.Form.Slug != "")
	s.show(w, "editor", status, d)
}

// preview renders Markdown from the editor as the published post will look. It is read-only and
// uses the same renderer as publishing.
func (s *Server) preview(w http.ResponseWriter, r *http.Request, q *req) {
	if !s.requireOwner(w, r, q) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	h, err := md.Render(r.FormValue("markdown"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("X-Slug-Base", store.SlugBase(strings.TrimSpace(r.FormValue("title")), r.FormValue("markdown"))) // the address the form suggests
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write([]byte(h))
}

func (s *Server) composeForm(w http.ResponseWriter, r *http.Request, q *req) {
	if !s.requireOwner(w, r, q) {
		return
	}
	// title, body and keywords prefill the form (e.g. from a bookmarklet); nothing is published until the owner submits
	v := r.URL.Query()
	title, body, kws := strings.TrimSpace(v.Get("title")), v.Get("body"), feed.SplitKeywords(v.Get("keywords"))
	var d func(*pageData)
	var canon, note string // a repost starts with its canonical link set; note says what could not be done
	if raw := v.Get("page"); raw != "" && httpURL(raw) == "" {
		// an address that is not a web page (a local file, say): there is nothing to bookmark, reply to or like, and
		// the server could not read it, so the page is left out; what the bookmarklet read still fills the form
		what := "it is not an http or https address"
		if u, err := url.Parse(strings.TrimSpace(raw)); err == nil && u.Scheme != "" {
			what = "it starts with \"" + u.Scheme + ":\""
		}
		note = "That address is not a web page (" + what + "), and only web pages can be bookmarked, replied to or liked, so it was left out."
		info := feed.ParentInfo{Title: v.Get("ptitle"), Description: v.Get("pdesc")}.Clean()
		title = orStr(title, info.Title)
		if body == "" && info.Description != "" {
			body = "> " + strings.ReplaceAll(info.Description, "\n", "\n> ") + "\n"
		}
	}
	if page := httpURL(v.Get("page")); page != "" {
		// the bookmarklet's page: a bookmark card, a reply to it (the default when the page can take a
		// Webmention), a like of it, or a repost of its text
		info := feed.ParentInfo{Title: v.Get("ptitle"), Description: v.Get("pdesc"), Image: v.Get("pimg")}.Clean()
		mode := v.Get("mode")
		if mode != "reply" && mode != "bookmark" && mode != "like" && mode != "repost" {
			mode = "bookmark"
			if v.Get("wm") == "1" {
				mode = "reply"
			}
		}
		var modes []modeLink
		for _, m := range []struct{ key, label string }{{"bookmark", "Bookmark"}, {"reply", "Reply"}, {"like", "Like"}, {"repost", "Repost"}} {
			q2 := url.Values{}
			for k, vs := range v {
				q2[k] = vs
			}
			q2.Set("mode", m.key)
			modes = append(modes, modeLink{Label: m.label, Href: "/compose?" + q2.Encode(), Current: m.key == mode})
		}
		feeds := pageFeeds(q, page, v["feed"], v["ftitle"])
		d = func(d *pageData) { d.Modes, d.PageFeeds = modes, feeds }
		switch mode {
		case "like":
			dd := s.data(r, q, "Like this page")
			dd.Modes, dd.ReplyTo, dd.PInfo, dd.Parent, dd.PageFeeds = modes, page, info, newParentCard(page, info), feeds
			s.show(w, "likepage", http.StatusOK, dd)
			return
		case "reply":
			r.ParseForm()
			r.Form.Set("reply_to", page) // the editor reads these from the form
			r.Form.Set("ptitle", info.Title)
			r.Form.Set("pdesc", info.Description)
			r.Form.Set("pimg", info.Image)
		case "repost":
			src := s.repostSource(r.Context(), page)
			title, body, canon = orStr(src.Title, info.Title), src.Markdown, src.Canonical
			if body == "" { // nothing could be read: a card with the link, to paste the text under
				body = bookmarkBody(page, info)
				note = "The text of that page could not be read, so the form holds a card with its link. Paste the text you want to repost."
			} else {
				body = repostLine(canon) + body
			}
		default:
			title, body = info.Title, bookmarkBody(page, info)
		}
	}
	s.editor(w, r, q, http.StatusOK, "New post", "/compose", "Publish", "", title, body, kws, note, func(dd *pageData) {
		if d != nil {
			d(dd)
		}
		dd.Form.Canonical = canon
	})
}

// bookmarkBody is the Markdown of a bookmark card: the page's image, a quoted description and a link.
func bookmarkBody(page string, p feed.ParentInfo) string {
	var b strings.Builder
	if p.Image != "" {
		b.WriteString("![" + strings.NewReplacer("[", "", "]", "").Replace(p.Title) + "](" + p.Image + ")\n\n")
	}
	if p.Description != "" {
		b.WriteString("> " + p.Description + "\n\n")
	}
	b.WriteString("[" + siteHost(page) + "](" + strings.ReplaceAll(page, ")", "%29") + ")\n")
	return b.String()
}

func (s *Server) compose(w http.ResponseWriter, r *http.Request, q *req) {
	if !s.requireOwner(w, r, q) {
		return
	}
	title, body, kws := strings.TrimSpace(r.FormValue("title")), r.FormValue("markdown"), feed.SplitKeywords(r.FormValue("keywords"))
	slug := strings.TrimSpace(r.FormValue("slug"))
	canon := formCanonical(r)
	p, msg := s.create(r, q.host, title, body, slug, kws, canon, httpURL(r.FormValue("reply_to")), httpURL(r.FormValue("reply_feed")), parentFromForm(r), r.FormValue("unpublished") == "1")
	if msg != "" {
		s.editor(w, r, q, http.StatusBadRequest, "New post", "/compose", "Publish", "", title, body, kws, msg, func(d *pageData) { d.Form.Slug, d.Form.Canonical = slug, canon })
		return
	}
	if p.InReplyTo != "" && !p.Unpublished { // a reply belongs to a conversation: back to the timeline, at the post it answers
		dest := timelineBack(r.FormValue("back"))
		if dest == "" {
			dest = "/timeline"
		}
		http.Redirect(w, r, withAnchor(dest, p.InReplyTo), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/posts/"+p.Slug, http.StatusSeeOther)
}

func (s *Server) ownPost(w http.ResponseWriter, r *http.Request, q *req) *store.Post {
	if !s.requireOwner(w, r, q) {
		return nil
	}
	p, err := q.sp.OwnPostBySlug(q.host.ID, r.PathValue("slug"))
	if err != nil || p.Deleted {
		http.NotFound(w, r)
		return nil
	}
	return p
}

func (s *Server) editForm(w http.ResponseWriter, r *http.Request, q *req) {
	if p := s.ownPost(w, r, q); p != nil {
		s.showEdit(w, r, q, p, "")
	}
}

// showEdit shows a post's editor; checked, if any, says what a look at the post's copy on Threads has just found.
func (s *Server) showEdit(w http.ResponseWriter, r *http.Request, q *req, p *store.Post, checked string, raw ...string) {
	{
		path := "/posts/" + p.Slug
		s.editor(w, r, q, http.StatusOK, editHeading(p), path+"/edit", "Save", path+"/delete", p.Title, p.Markdown, p.Keywords, "", func(d *pageData) {
			d.Form.Canonical, d.Unpublished = p.Canonical, p.Unpublished
			if c, err := q.sp.XPostCopy(q.host.ID, p.ID, bluesky); err == nil && c.URI == "" {
				d.XPSend = false
			}
			if c, err := q.sp.XPostCopy(q.host.ID, p.ID, threads); err == nil && c.URI == "" {
				d.XTSend = false
			}
			d.SendNow = s.sendNowOffers(r, q, p, path)
			if s.checkNowOffered(r, q, p) {
				d.CheckNow = path + "/check/threads"
			}
			d.Checked = checked
			if len(raw) > 0 {
				d.CheckedRaw = raw[0]
			}
		})
	}
}

// sendNowOffers lists the networks a published post could be sent to now: it is connected, and the post has no copy there.
func (s *Server) sendNowOffers(r *http.Request, q *req, p *store.Post, path string) []sendNow {
	if !s.cfg.Crosspost || p.Unpublished || p.Deleted || p.InReplyTo != "" {
		return nil
	}
	var out []sendNow
	for _, n := range s.xpOpen(r) {
		if _, err := q.sp.XPostAccount(q.host.ID, n.name); err != nil {
			continue
		}
		if c, err := q.sp.XPostCopy(q.host.ID, p.ID, n.name); err == nil && c.URI != "" {
			continue
		}
		name := "Bluesky"
		if n.name == threads {
			name = "Threads"
		}
		out = append(out, sendNow{Name: name, Action: path + "/send/" + n.name})
	}
	return out
}

// checkNowOffered says whether the post's editor offers to look at its copy on Threads now: crosspost is on, Threads is
// connected, and the post has a copy there.
func (s *Server) checkNowOffered(r *http.Request, q *req, p *store.Post) bool {
	if !s.cfg.Crosspost || p.Unpublished || p.Deleted {
		return false
	}
	if _, err := q.sp.XPostAccount(q.host.ID, threads); err != nil {
		return false
	}
	c, err := q.sp.XPostCopy(q.host.ID, p.ID, threads)
	return err == nil && c.URI != ""
}

// checkNowForm looks at the post's copy on Threads at once, as the scheduled look does, and says what it found.
func (s *Server) checkNowForm(w http.ResponseWriter, r *http.Request, q *req) {
	p := s.ownPost(w, r, q)
	if p == nil || !s.checkNowOffered(r, q, p) {
		http.NotFound(w, r)
		return
	}
	acct, err := q.sp.XPostAccount(q.host.ID, threads)
	c, cerr := q.sp.XPostCopy(q.host.ID, p.ID, threads)
	if err != nil || cerr != nil {
		http.NotFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()
	notes, err := s.thCollect(ctx, q.sp, q.host.ID, acct, p.ID, c.URI)
	var out []string
	if err != nil {
		out = append(out, "Threads would not say: "+err.Error())
	} else {
		likes := q.sp.XPostLikes(q.host.ID, threads)[p.ID]
		n := 0
		for _, st := range []string{store.StatusPending, store.StatusApproved} {
			rs, _ := q.sp.RepliesFor(p.ID, st)
			for _, x := range rs {
				if isThreadsSource(x.Source) {
					n++
				}
			}
		}
		out = append(out, fmt.Sprintf("Looked at Threads just now: %d %s counted, %d %s here from Threads.", likes, plural(likes, "like", "likes"), n, plural(n, "reply", "replies")))
	}
	s.showEdit(w, r, q, p, strings.Join(append(out, notes...), " "), s.thRaw(ctx, acct, c.URI))
}

// thRaw is what Threads itself says about a copy's numbers, as it came, for the owner to read when the count looks wrong.
// The token is not part of it.
func (s *Server) thRaw(ctx context.Context, acct *store.XAccount, media string) string {
	var b strings.Builder
	for _, m := range []string{"likes", "likes,replies,reposts,quotes,views"} {
		var raw json.RawMessage
		fmt.Fprintf(&b, "GET /%s/insights?metric=%s\n", media, m)
		if err := s.thCall(ctx, "GET", "/v1.0/"+media+"/insights", url.Values{"metric": {m}}, acct.Secret, &raw); err != nil {
			fmt.Fprintf(&b, "  refused: %v\n", err)
			continue
		}
		fmt.Fprintf(&b, "  %s\n", raw)
	}
	// the post itself may carry a count of its own; fields Threads does not know are refused, and the refusal is shown
	for _, f := range []string{"id,has_replies,like_count,reply_count", "id,has_replies"} {
		var raw json.RawMessage
		fmt.Fprintf(&b, "GET /%s?fields=%s\n", media, f)
		if err := s.thCall(ctx, "GET", "/v1.0/"+media, url.Values{"fields": {f}}, acct.Secret, &raw); err != nil {
			fmt.Fprintf(&b, "  refused: %v\n", err)
			continue
		}
		fmt.Fprintf(&b, "  %s\n", raw)
		break
	}
	out := b.String()
	if len(out) > 2000 {
		out = out[:2000] + "…"
	}
	return out
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// sendNow queues the copy of an already published post on a network it is not on, whatever the account's setting for
// new posts, and shows the post.
func (s *Server) sendNowForm(w http.ResponseWriter, r *http.Request, q *req) {
	p := s.ownPost(w, r, q)
	if p == nil {
		return
	}
	for _, o := range s.sendNowOffers(r, q, p, "") {
		if o.Action != "/send/"+r.PathValue("network") {
			continue
		}
		network := r.PathValue("network")
		if c, err := q.sp.XPostCopy(q.host.ID, p.ID, network); err == nil && c.URI == "" {
			q.sp.XPostDropCopy(q.host.ID, p.ID, network) // kept off before: not any more
		}
		q.sp.Enqueue(store.QueueXP, q.host.ID, "create:"+strconv.FormatInt(p.ID, 10)+":"+s.postURL(r, p.ID), network)
		s.kick()
		http.Redirect(w, r, "/posts/"+p.Slug, http.StatusSeeOther)
		return
	}
	http.NotFound(w, r)
}

func (s *Server) edit(w http.ResponseWriter, r *http.Request, q *req) {
	p := s.ownPost(w, r, q)
	if p == nil {
		return
	}
	title, body, kws := strings.TrimSpace(r.FormValue("title")), r.FormValue("markdown"), feed.SplitKeywords(r.FormValue("keywords"))
	path := "/posts/" + p.Slug
	canon := formCanonical(r)
	if _, msg := s.update(r, q.host, p.ID, title, body, kws, canon); msg != "" {
		s.editor(w, r, q, http.StatusBadRequest, editHeading(p), path+"/edit", "Save", path+"/delete", title, body, kws, msg, func(d *pageData) { d.Form.Canonical, d.Unpublished = canon, p.Unpublished })
		return
	}
	if p.Unpublished && r.FormValue("publish") == "1" { // saved; publishing is asked about first
		http.Redirect(w, r, path+"/publish", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/posts/"+p.Slug, http.StatusSeeOther)
}

func (s *Server) deleteForm(w http.ResponseWriter, r *http.Request, q *req) {
	p := s.ownPost(w, r, q)
	if p == nil {
		return
	}
	if err := s.deletePost(r, q.host, p); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	dest := "/"
	if p.Unpublished {
		dest = "/unpublished"
	}
	http.Redirect(w, r, dest, http.StatusSeeOther)
}

// create validates, renders and stores a new post, and for a reply, links it into its thread.
// Unless it is saved unpublished, it is then sent out (see announce). msg is a user-facing validation error.
func (s *Server) create(r *http.Request, u *store.User, title, markdown, slug string, keywords []string, canonical, replyTo, replyFeed string, parent feed.ParentInfo, unpublished bool) (*store.Post, string) {
	if strings.TrimSpace(markdown) == "" {
		return nil, "Write something first."
	}
	canonical, msg := cleanCanonical(canonical)
	if msg != "" {
		return nil, msg
	}
	html, err := md.Render(markdown)
	if err != nil {
		return nil, err.Error()
	}
	n := store.NewPost{UserID: u.ID, Title: title, Markdown: markdown, HTML: html, Keywords: keywords, Slug: slug, Canonical: canonical, Unpublished: unpublished}
	if replyTo != "" {
		if parent.Empty() {
			parent = s.parentSnapshot(r, reqOf(r), replyTo)
		}
		n.Parent = parent
		n.InReplyTo = replyTo
		n.InReplyToFeed, n.Root, n.RootFeed = s.resolveThread(r.Context(), s.base(r), reqOf(r).sp, replyTo, replyFeed)
	}
	p, err := reqOf(r).sp.AddPost(n)
	if err != nil {
		if msg, ok := slugMessage(err); ok {
			return nil, msg
		}
		return nil, err.Error()
	}
	s.xpChoice(r, p)
	if !p.Unpublished {
		s.announce(r, p)
	}
	return p, ""
}

// announce sends a post that has just become public on its way: a Webmention to what it replies to, the fediverse,
// and the readers of the feed on this server.
func (s *Server) announce(r *http.Request, p *store.Post) {
	s.items.drop(s.postURL(r, p.ID))
	if p.InReplyTo != "" {
		s.notify(reqOf(r).sp, s.postURL(r, p.ID), p.InReplyTo)
	}
	s.federate(r, p, "create")
	s.crosspost(r, p, "create")
	s.refreshOwnFeed(r)
}

// maxCanonical is the longest canonical address accepted.
const maxCanonical = 2000

// cleanCanonical checks the address a post says it first appeared at: empty (an original), or an http(s) address.
// The second result is a sentence for the author when it cannot be used.
func cleanCanonical(s string) (string, string) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", ""
	}
	if len(s) > maxCanonical || httpURL(s) == "" || strings.ContainsAny(s, " \t\r\n") {
		return "", "The canonical link must be a web address that starts with http:// or https://."
	}
	return httpURL(s), ""
}

// formCanonical is the canonical address typed in the editor. It counts only while "This is a repost" is checked,
// so unchecking the box removes it.
func formCanonical(r *http.Request) string {
	if r.FormValue("repost") != "1" {
		return ""
	}
	return r.FormValue("canonical")
}

// slugMessage is the sentence for an address that cannot be used.
func slugMessage(err error) (string, bool) {
	switch {
	case errors.Is(err, store.ErrBadSlug):
		return "The address needs letters or digits, and at most 80 characters.", true
	}
	return "", false
}

// update replaces a post's content and, for a reply, tells the parent it changed.
func (s *Server) update(r *http.Request, u *store.User, id int64, title, markdown string, keywords []string, canonical string) (*store.Post, string) {
	if strings.TrimSpace(markdown) == "" {
		return nil, "Write something first."
	}
	canonical, msg := cleanCanonical(canonical)
	if msg != "" {
		return nil, msg
	}
	html, err := md.Render(markdown)
	if err != nil {
		return nil, err.Error()
	}
	p, err := reqOf(r).sp.UpdatePost(u.ID, id, title, markdown, html, keywords, canonical)
	if err != nil {
		return nil, err.Error()
	}
	if p.Unpublished { // nobody has it: there is nobody to tell
		s.xpChoice(r, p)
		return p, ""
	}
	s.items.drop(s.postURL(r, p.ID))
	if p.InReplyTo != "" {
		s.notify(reqOf(r).sp, s.postURL(r, p.ID), p.InReplyTo)
	}
	s.federate(r, p, "update")
	s.refreshOwnFeed(r)
	return p, ""
}

// deletePost tombstones a post and, for a reply, tells the parent it is gone.
func (s *Server) deletePost(r *http.Request, u *store.User, p *store.Post) error {
	if err := reqOf(r).sp.DeletePost(u.ID, p.ID); err != nil {
		return err
	}
	if p.Unpublished {
		return nil
	}
	s.items.drop(s.postURL(r, p.ID))
	if p.InReplyTo != "" {
		s.notify(reqOf(r).sp, s.postURL(r, p.ID), p.InReplyTo)
	}
	s.federate(r, p, "delete")
	s.crosspost(r, p, "delete")
	s.refreshOwnFeed(r)
	return nil
}

// refreshOwnFeed updates this instance's cached copy of the host user's feed right after a change,
// when anyone on this instance follows it, so local followers see it at once instead of at the next
// poll. Followers on other instances still wait for their own poll: RSS is pull-based.
func (s *Server) refreshOwnFeed(r *http.Request) {
	own := s.base(r) + "/feed.xml"
	if !s.st.Followed(own) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
	defer cancel()
	s.Refresh(ctx, own)
}
