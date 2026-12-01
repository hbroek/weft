package web

import (
	"errors"
	"html/template"
	"net/http"

	"github.com/hbroek/weft/internal/store"
)

// Unpublished posts are their author's alone, signed in: saved from the editor, seen at their own address and in
// the list here, and published only after the author is asked. Nothing is sent anywhere until then.

// maxUnpublished is how many unpublished posts the list shows.
const maxUnpublished = 500

func editHeading(p *store.Post) string {
	if p.Unpublished {
		return "Edit unpublished post"
	}
	return "Edit post"
}

// showUnpublished is the page of an unpublished post, and with confirm the question whether to publish it. The
// caller has made sure it is the author who asks.
func (s *Server) showUnpublished(w http.ResponseWriter, r *http.Request, q *req, p *store.Post, confirm bool) {
	w.Header().Set("Cache-Control", "private, no-store")
	d := s.data(r, q, orStr(p.Title, "Not published"))
	d.Confirming = confirm
	pp := pagePost{
		Title: p.Title, URL: "/posts/" + p.Slug, HTML: template.HTML(p.HTML), // rendered by goldmark in safe mode
		InReplyTo: p.InReplyTo, Parent: newParentCard(p.InReplyTo, p.Parent), Keywords: p.Keywords, Canonical: p.Canonical, CanonicalHost: siteHost(p.Canonical),
	}
	if p.InReplyTo != "" && pp.Parent == nil {
		_, pp.Parent = s.replyContext(r, q, p.InReplyTo)
	}
	d.Posts = []pagePost{pp}
	s.show(w, "unpublished", http.StatusOK, d)
}

func (s *Server) unpublishedList(w http.ResponseWriter, r *http.Request, q *req) {
	if !s.requireOwner(w, r, q) {
		return
	}
	ps, err := q.sp.UnpublishedPosts(q.host.ID, maxUnpublished)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	d := s.data(r, q, "Not published")
	for _, p := range ps {
		d.Posts = append(d.Posts, pagePost{
			Title: orStr(p.Title, oneLine(p.Markdown, 80)), URL: "/posts/" + p.Slug,
			ISO: p.Created.UTC().Format("2006-01-02T15:04:05Z"), Date: stampAt(p.Created), Ago: ago(p.Created),
		})
	}
	s.show(w, "unpublishedlist", http.StatusOK, d)
}

// publishForm asks the author whether to publish. A post that is public already is just shown.
func (s *Server) publishForm(w http.ResponseWriter, r *http.Request, q *req) {
	p := s.ownPost(w, r, q)
	if p == nil {
		return
	}
	if !p.Unpublished {
		http.Redirect(w, r, "/posts/"+p.Slug, http.StatusSeeOther)
		return
	}
	s.showUnpublished(w, r, q, p, true)
}

// publish is the author's yes. Asked twice (a double click), the post goes out once.
func (s *Server) publish(w http.ResponseWriter, r *http.Request, q *req) {
	p := s.ownPost(w, r, q)
	if p == nil {
		return
	}
	pub, err := q.sp.Publish(q.host.ID, p.ID)
	switch {
	case err == nil:
		s.announce(r, pub)
	case !errors.Is(err, store.ErrNotFound):
		http.Error(w, err.Error(), 500)
		return
	}
	http.Redirect(w, r, "/posts/"+p.Slug, http.StatusSeeOther)
}
