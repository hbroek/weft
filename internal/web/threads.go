package web

import (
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

// Crossposting to Threads, through Meta's Threads API. It works like the copy to Bluesky (see bluesky.go): the post stays
// here, a new one that is not a reply or a repost is queued when published, and a copy goes with a link back; deleting
// the post deletes the copy. The account connects with an access token from the Meta developer dashboard (for an app
// the account holder made, with themselves as a tester, which needs no review by Meta). The token lasts 60 days and is
// refreshed in time from the queue.

const (
	threads           = "threads"
	defaultThreadsAPI = "https://graph.threads.com"
	thMaxText         = 500 // characters; an emoji counts as the bytes it takes
	thMaxPictures     = 10
	thRefreshEvery    = 30 * 24 * time.Hour
)

// thCost is how many characters Threads counts a text as: its characters, but a character outside the plain ones (an
// emoji, say) as the bytes it takes. A little more than Threads counts for some scripts, which only cuts earlier.
func thCost(t string) int {
	n := 0
	for _, r := range t {
		if r < 0x2000 {
			n++
		} else {
			n += utf8.RuneLen(r)
		}
	}
	return n
}

var thRules = textRules{max: thMaxText, cost: thCost}

func (s *Server) thBase() string {
	if s.threadsBase != "" {
		return s.threadsBase
	}
	return defaultThreadsAPI
}

// thError is what Threads answered when it was not a success.
type thError struct {
	Status int
	Msg    string
}

func (e *thError) Error() string {
	if e.Msg == "" {
		return fmt.Sprintf("Threads answered %d", e.Status)
	}
	return fmt.Sprintf("Threads answered %d: %s", e.Status, e.Msg)
}

// retry is true for what may pass: Threads busy, or not reached.
func thRetry(err error) bool {
	e, ok := err.(*thError)
	return !ok || e.Status >= 500 || e.Status == http.StatusTooManyRequests
}

// thCall asks Threads (form parameters, the token as a bearer) and reads the answer into out, if given.
func (s *Server) thCall(ctx context.Context, method, path string, params url.Values, token string, out any) error {
	var body *strings.Reader
	target := s.thBase() + path
	if method == "GET" || method == "DELETE" {
		if len(params) > 0 {
			target += "?" + params.Encode()
		}
		body = strings.NewReader("")
	} else {
		body = strings.NewReader(params.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return err
	}
	if method == "POST" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("User-Agent", "Weft/0.1 (+https://weftseed.com)")
	status, b, err := s.web.Do(req)
	if err != nil {
		return err
	}
	if status < 200 || status > 299 {
		var e struct {
			Error        struct{ Message string }
			ErrorMessage string `json:"error_message"`
		}
		json.Unmarshal(b, &e)
		return &thError{Status: status, Msg: orStr(orStr(e.Error.Message, e.ErrorMessage), short(b))}
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			return fmt.Errorf("Threads' answer could not be read")
		}
	}
	return nil
}

// thWho is the account a token belongs to.
func (s *Server) thWho(ctx context.Context, token string) (id, username string, err error) {
	var me struct{ ID, Username string }
	if err := s.thCall(ctx, "GET", "/v1.0/me", url.Values{"fields": {"id,username"}}, token, &me); err != nil {
		return "", "", err
	}
	if me.ID == "" {
		return "", "", fmt.Errorf("Threads did not say whose token this is")
	}
	return me.ID, me.Username, nil
}

type thToken struct {
	Token   string `json:"access_token"`
	Expires int64  `json:"expires_in"`
}

func (t thToken) end() time.Time {
	if t.Expires <= 0 {
		return time.Time{}
	}
	return time.Now().Add(time.Duration(t.Expires) * time.Second)
}

// thPictures finds the pictures of a post that Threads can take, as addresses Threads can fetch: those kept on the
// account's site (public) and those on other sites that are JPEG or PNG by their address. left says what was left out.
func (s *Server) thPictures(sp *store.Space, p *store.Post, link string) (out []bskyPicture, left []string) {
	lu, err := url.Parse(link)
	if err != nil {
		return nil, nil
	}
	_, images := federateHTML(p.HTML, lu.Scheme+"://"+lu.Host)
	for i, im := range images {
		if len(out) == thMaxPictures {
			left = append(left, fmt.Sprintf("%d more pictures", len(images)-i))
			break
		}
		skip := func(why string) { left = append(left, fmt.Sprintf("picture %d (%s)", i+1, why)) }
		u, err := url.Parse(im.URL)
		if err != nil {
			continue
		}
		if name, ok := strings.CutPrefix(u.Path, "/media/"); ok && mediaName.MatchString(name) && strings.EqualFold(u.Host, lu.Host) {
			m, err := sp.Media(name)
			switch {
			case err != nil:
				skip("it is not kept here")
			case m.Mime != "image/jpeg" && m.Mime != "image/png":
				skip("Threads takes JPEG and PNG only")
			case m.Size > 8<<20:
				skip("more than 8 MB")
			case m.Width > 0 && m.Height > 0 && (m.Width > 10*m.Height || m.Height > 10*m.Width):
				skip("too wide or too tall for Threads")
			default:
				out = append(out, bskyPicture{Alt: im.Alt, URL: im.URL})
			}
			continue
		}
		ext := strings.ToLower(u.Path)
		if strings.HasSuffix(ext, ".jpg") || strings.HasSuffix(ext, ".jpeg") || strings.HasSuffix(ext, ".png") {
			out = append(out, bskyPicture{Alt: im.Alt, URL: im.URL})
			continue
		}
		skip("Threads takes JPEG and PNG only")
	}
	return out, left
}

// thWait waits until Threads has fetched what a container holds, for up to a minute.
func (s *Server) thWait(ctx context.Context, token, container string) error {
	deadline := time.Now().Add(55 * time.Second)
	for {
		var st struct {
			Status       string
			ErrorMessage string `json:"error_message"`
		}
		if err := s.thCall(ctx, "GET", "/v1.0/"+container, url.Values{"fields": {"status,error_message"}}, token, &st); err != nil {
			return err
		}
		switch st.Status {
		case "FINISHED", "PUBLISHED":
			return nil
		case "ERROR", "EXPIRED":
			return &thError{Status: 400, Msg: "Threads could not take it: " + orStr(st.ErrorMessage, st.Status)}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("Threads was still fetching the picture after a minute")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(s.thPoll()):
		}
	}
}

func (s *Server) thPoll() time.Duration {
	if s.threadsBase != "" { // a test
		return 10 * time.Millisecond
	}
	return 3 * time.Second
}

var thLink = regexp.MustCompile(`https?://[^\s]+`)

// thCreate makes the container for a post and returns its number.
func (s *Server) thCreate(ctx context.Context, acct *store.XAccount, p *store.Post, link string, pics []bskyPicture) (string, error) {
	body := bskyBody(p.HTML)
	title := strings.TrimSpace(p.Title)
	text := crossText(thRules, title, body, link, len(pics) > 0)
	path := "/v1.0/" + acct.DID + "/threads"
	var res struct{ ID string }
	switch {
	case len(pics) == 0:
		params := url.Values{"media_type": {"TEXT"}, "text": {text}}
		seen := map[string]bool{}
		for _, l := range thLink.FindAllString(text, -1) {
			seen[l] = true
		}
		if !seen[link] && len(seen) < 5 { // a card for the link back, when the links in the text leave room (at most five)
			params.Set("link_attachment", link)
		}
		err := s.thCall(ctx, "POST", path, params, acct.Secret, &res)
		return res.ID, err
	case len(pics) == 1:
		params := url.Values{"media_type": {"IMAGE"}, "image_url": {pics[0].URL}, "text": {text}}
		if pics[0].Alt != "" {
			params.Set("alt_text", pics[0].Alt)
		}
		err := s.thCall(ctx, "POST", path, params, acct.Secret, &res)
		return res.ID, err
	}
	var ids []string
	for _, pic := range pics {
		params := url.Values{"media_type": {"IMAGE"}, "image_url": {pic.URL}, "is_carousel_item": {"true"}}
		if pic.Alt != "" {
			params.Set("alt_text", pic.Alt)
		}
		var item struct{ ID string }
		if err := s.thCall(ctx, "POST", path, params, acct.Secret, &item); err != nil {
			return "", err
		}
		ids = append(ids, item.ID)
	}
	for _, id := range ids {
		if err := s.thWait(ctx, acct.Secret, id); err != nil {
			return "", err
		}
	}
	err := s.thCall(ctx, "POST", path, url.Values{"media_type": {"CAROUSEL"}, "children": {strings.Join(ids, ",")}, "text": {text}}, acct.Secret, &res)
	return res.ID, err
}

// sendThreads is one try of a queued job for Threads: a copy (create), the removal of a copy (delete) or the refresh
// of the token (refresh). The results are those of sendCrosspost.
func (s *Server) sendThreads(ctx context.Context, sp *store.Space, u *store.User, acct *store.XAccount, it store.QueueItem) (string, bool, time.Duration, int64) {
	finish := func(n string, again bool) (string, bool, time.Duration, int64) {
		sp.XPostNote(u.ID, threads, n)
		return n, again, 0, 0
	}
	parts := strings.SplitN(it.Source, ":", 3)
	if len(parts) < 2 {
		return "unknown job", false, 0, 0
	}
	ctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	switch parts[0] {
	case "refresh":
		var t thToken
		err := s.thCall(ctx, "GET", "/refresh_access_token", url.Values{"grant_type": {"th_refresh_token"}, "access_token": {acct.Secret}}, "", &t)
		if err != nil {
			if thRetry(err) {
				return "could not refresh the Threads token yet: " + err.Error(), true, 6 * time.Hour, 1000
			}
			return finish("The Threads token could not be refreshed and has probably expired. Connect Threads again with a new token. ("+err.Error()+")", false)
		}
		if t.Token == "" {
			t.Token = acct.Secret
		}
		sp.XPostToken(u.ID, threads, t.Token, t.end())
		sp.XPostNote(u.ID, threads, "the Threads token was refreshed")
		return "refreshed", true, thRefreshEvery, 1000
	case "create":
		if len(parts) < 3 {
			return "unknown job", false, 0, 0
		}
		id, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			return "unknown job", false, 0, 0
		}
		if _, err := sp.XPostCopy(u.ID, id, threads); err == nil {
			return "already sent", false, 0, 0
		}
		p, err := sp.Post(u.ID, id)
		if err != nil || p.Deleted {
			return "the post is gone", false, 0, 0
		}
		pics, left := s.thPictures(sp, p, parts[2])
		container, err := s.thCreate(ctx, acct, p, parts[2], pics)
		if err == nil && len(pics) > 0 {
			err = s.thWait(ctx, acct.Secret, container)
		}
		var res struct{ ID string }
		if err == nil {
			err = s.thCall(ctx, "POST", "/v1.0/"+acct.DID+"/threads_publish", url.Values{"creation_id": {container}}, acct.Secret, &res)
		}
		if err != nil {
			return finish(err.Error(), thRetry(err))
		}
		var meta struct{ Permalink string }
		s.thCall(ctx, "GET", "/v1.0/"+res.ID, url.Values{"fields": {"permalink"}}, acct.Secret, &meta)
		sp.XPostSetCopy(u.ID, id, threads, res.ID, meta.Permalink)
		sp.Enqueue(store.QueueXP, u.ID, "poll:"+parts[1], threads) // and then look for what comes back to it
		n := "sent to Threads: " + orStr(meta.Permalink, res.ID)
		if len(left) > 0 {
			n += ". Left out: " + strings.Join(left, "; ")
		}
		return finish(n, false)
	case "poll":
		id, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			return "unknown job", false, 0, 0
		}
		c, err := sp.XPostCopy(u.ID, id, threads)
		if err != nil || c.URI == "" {
			return "there is no copy to look at", false, 0, 0
		}
		if p, err := sp.Post(u.ID, id); err != nil || p.Deleted {
			return "the post is gone", false, 0, 0
		}
		notes, err := s.thCollect(ctx, sp, u.ID, acct, id, c.URI)
		if len(notes) > 0 { // say what the token cannot do; what it can do goes on
			sp.XPostNote(u.ID, threads, strings.Join(notes, ". "))
		}
		if err != nil {
			if e, ok := err.(*thError); ok && (e.Status == http.StatusNotFound || e.Status == http.StatusBadRequest) {
				return "the copy is no longer on Threads", false, 0, 0
			}
			sp.XPostNote(u.ID, threads, "Looking for replies and likes failed: "+err.Error())
			return err.Error(), true, 0, 0
		}
		if len(notes) == 0 && (strings.HasPrefix(acct.Note, "Looking for replies") || strings.HasPrefix(acct.Note, "Likes could not")) {
			sp.XPostNote(u.ID, threads, "looked for replies and likes") // a problem that has passed is not left standing
		}
		return "looked for replies and likes", true, bskyPollDelay(it.Attempts), bskyPolls
	case "delete":
		id, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			return "unknown job", false, 0, 0
		}
		c, err := sp.XPostCopy(u.ID, id, threads)
		if err != nil {
			return "there is no copy", false, 0, 0
		}
		err = s.thCall(ctx, "DELETE", "/v1.0/"+c.URI, nil, acct.Secret, nil)
		if err != nil && thRetry(err) {
			return finish(err.Error(), true)
		}
		sp.XPostDropCopy(u.ID, id, threads)
		if err != nil {
			return finish("the copy on Threads could not be removed: "+err.Error(), false)
		}
		return finish("the copy on Threads was removed", false)
	}
	return "unknown job", false, 0, 0
}

// threadsOpen says whether this request's account may use Threads. Crossposting to Threads is still in progress, so it
// is open only to the hosts in Config.ThreadsHosts and hidden for everyone else.
func (s *Server) threadsOpen(r *http.Request) bool {
	if !s.cfg.Crosspost {
		return false
	}
	h, _ := splitHost(r.Host)
	for _, o := range s.cfg.ThreadsHosts {
		if o == h {
			return true
		}
	}
	return false
}

// xpOpen are the networks this request's account may use: Bluesky always, Threads only where it is open.
func (s *Server) xpOpen(r *http.Request) []struct{ name, field, marker string } {
	if s.threadsOpen(r) {
		return xpNetworks
	}
	return xpNetworks[:1]
}

// ---- the profile ----

type xtView struct {
	Set      bool
	Username string
	Auto     bool
	Note     string
	Until    string // when the token ends, if known
}

func (s *Server) xtView(q *req) *xtView {
	if !s.cfg.Crosspost {
		return nil
	}
	v := &xtView{Auto: true}
	if a, err := q.sp.XPostAccount(q.host.ID, threads); err == nil {
		v.Set, v.Username, v.Auto, v.Note = true, a.Identifier, a.Auto, a.Note
		if !a.Expires.IsZero() {
			v.Until = a.Expires.Format("2 January 2006")
		}
	}
	return v
}

// xtSave connects Threads. The token is the one from the Meta dashboard; with the app's secret as well (used once, not
// kept) a short-lived token is exchanged for one that lasts 60 days. Weft asks Threads whose token it is, so a wrong one
// is found now.
func (s *Server) xtSave(w http.ResponseWriter, r *http.Request, q *req) {
	if !s.threadsOpen(r) {
		http.NotFound(w, r)
		return
	}
	if !s.requireOwner(w, r, q) {
		return
	}
	fail := func(msg string) {
		s.renderProfile(w, r, q, http.StatusBadRequest, msg, q.host.Display, q.host.Bio, q.host.Avatar)
	}
	token, secret := strings.TrimSpace(r.FormValue("token")), strings.TrimSpace(r.FormValue("app_secret"))
	old, oerr := q.sp.XPostAccount(q.host.ID, threads)
	if token == "" && oerr == nil {
		token = old.Secret // nothing was typed: the one kept
	}
	if token == "" {
		fail("Give a Threads access token. Make one in the Meta developer dashboard for your app, with yourself as a Threads tester.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	var expires time.Time
	if secret != "" {
		var t thToken
		if err := s.thCall(ctx, "GET", "/access_token", url.Values{"grant_type": {"th_exchange_token"}, "client_secret": {secret}, "access_token": {token}}, "", &t); err != nil {
			fail("Threads would not exchange the token for one that lasts: " + err.Error())
			return
		}
		token, expires = t.Token, t.end()
	}
	id, username, err := s.thWho(ctx, token)
	if err != nil {
		fail("Threads did not accept the token: " + err.Error())
		return
	}
	if expires.IsZero() && oerr == nil && old.Secret == token {
		expires = old.Expires
	}
	if err := q.sp.XPostSave(q.host.ID, store.XAccount{Network: threads, Identifier: username, DID: id, Secret: token, Auto: r.FormValue("auto") == "1", Expires: expires}); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	// a token that lasts 60 days is refreshed before then, starting a day and a bit after it was made, as Threads requires
	q.sp.EnqueueAfter(store.QueueXP, q.host.ID, "refresh:0", threads, 25*time.Hour)
	s.kick()
	http.Redirect(w, r, "/profile#threads", http.StatusSeeOther)
}

// xtRemove forgets the token. Copies already on Threads stay there.
func (s *Server) xtRemove(w http.ResponseWriter, r *http.Request, q *req) {
	if !s.threadsOpen(r) {
		http.NotFound(w, r)
		return
	}
	if !s.requireOwner(w, r, q) {
		return
	}
	q.sp.XPostRemove(q.host.ID, threads)
	http.Redirect(w, r, "/profile#threads", http.StatusSeeOther)
}

// ---- what comes back ----

// thWebs are the addresses a reply's permalink may start with.
var thWebs = []string{"https://www.threads.com/", "https://www.threads.net/", "https://threads.com/", "https://threads.net/"}

func isThreadsSource(src string) bool {
	for _, w := range thWebs {
		if strings.HasPrefix(src, w) {
			return true
		}
	}
	return false
}

// thNoPermission is true when Threads refused for want of a permission the token does not carry.
func thNoPermission(err error) bool {
	e, ok := err.(*thError)
	return ok && (e.Status == http.StatusForbidden || strings.Contains(strings.ToLower(e.Msg), "permission"))
}

// thCollect looks at a copy on Threads: the replies to it are kept as replies awaiting approval, as for Bluesky, and
// the number of likes it has is kept (Threads says how many, not who). It returns notes for what could not be read.
func (s *Server) thCollect(ctx context.Context, sp *store.Space, uid int64, acct *store.XAccount, postID int64, media string) (notes []string, err error) {
	seen := map[string]bool{}
	after, complete := "", false
	for page := 0; page < 3; page++ {
		q := url.Values{"fields": {"id,text,username,permalink,timestamp,hide_status"}}
		if after != "" {
			q.Set("after", after)
		}
		var out struct {
			Data []struct {
				ID, Text, Username, Permalink, Timestamp string
				HideStatus                               string `json:"hide_status"`
			}
			Paging struct{ Cursors struct{ After string } }
		}
		if err := s.thCall(ctx, "GET", "/v1.0/"+media+"/replies", q, acct.Secret, &out); err != nil {
			if thNoPermission(err) {
				notes = append(notes, "Replies were not read: the token lacks the threads_read_replies permission (add it in the Meta dashboard and connect Threads again with a new token)")
				break
			}
			return notes, err
		}
		for _, r := range out.Data {
			text := strings.TrimSpace(r.Text)
			if r.Permalink == "" || text == "" || r.HideStatus == "HIDDEN" {
				continue
			}
			own := acct.Identifier != "" && r.Username != "" && strings.EqualFold(r.Username, acct.Identifier) // the account's own reply under its post: no one to approve
			if rs := []rune(text); len(rs) > maxReplyRunes {
				text = string(rs[:maxReplyRunes])
			}
			seen[r.Permalink] = true
			prior, perr := sp.ReplyBySource(postID, r.Permalink)
			if perr == nil && prior.Status != store.StatusPending {
				continue // the owner has decided on these words: an edit on Threads does not change what was approved
			}
			if perr != nil && !own && sp.PendingReplyCount(uid) >= maxPendingReply {
				continue
			}
			status := ""
			if own {
				status = store.StatusApproved
			}
			author := "someone on Threads"
			if r.Username != "" {
				author = "@" + r.Username
			}
			md := strings.ReplaceAll(mdSpecial.Replace(text), "\n", "  \n")
			sp.UpsertPendingReply(store.Reply{PostID: postID, Source: r.Permalink, Author: author, Text: text, Markdown: md,
				Published: parseTime(r.Timestamp, time.Now()), Status: status})
		}
		after = out.Paging.Cursors.After
		if after == "" || len(out.Data) == 0 {
			complete = true
			break
		}
	}
	if complete { // a reply that was taken back on Threads goes from here too
		for _, st := range []string{store.StatusPending, store.StatusApproved} {
			old, _ := sp.RepliesFor(postID, st)
			for _, r := range old {
				if isThreadsSource(r.Source) && !seen[r.Source] {
					sp.DeleteReply(postID, r.Source)
				}
			}
		}
	}
	var lk struct {
		Data []struct {
			Name   string
			Values []struct{ Value int }
		}
	}
	if err := s.thCall(ctx, "GET", "/v1.0/"+media+"/insights", url.Values{"metric": {"likes"}}, acct.Secret, &lk); err != nil {
		if thNoPermission(err) {
			return append(notes, "Likes were not counted: the token lacks the threads_manage_insights permission (add it in the Meta dashboard and connect Threads again with a new token)"), nil
		}
		if thRetry(err) {
			return notes, err
		}
		// what Threads refuses about the count must not stop the replies from being looked at
		return append(notes, "Likes could not be counted: "+err.Error()), nil
	}
	counted := false
	for _, d := range lk.Data {
		if d.Name == "likes" && len(d.Values) > 0 {
			sp.XPostSetLikes(uid, postID, threads, d.Values[0].Value)
			counted = true
		}
	}
	if !counted {
		notes = append(notes, "Likes could not be counted: Threads sent no number of likes")
	}
	return notes, nil
}
