package web

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"
)

func TestAnAccountSaysWhoItWasAndMovesAway(t *testing.T) {
	a, _ := testKeys(t)
	s, cookie := inboxServer(t)
	rem := newRemote(t, a)
	id := "http://" + alice + "/"
	rem.post(s, followBody(rem, "1"), a) // bob follows
	flush(s)
	take(t, rem) // the Accept

	move := func(also, to string) int {
		return send(s, "POST", alice, "/profile/activitypub/move", cookie, url.Values{"also_known_as": {also}, "moved_to": {to}}).Code
	}
	if c := move("https://mastodon.social/users/old\n"+rem.srv.URL+"/users/carol", ""); c != 303 {
		t.Fatalf("also known as: %d", c)
	}
	doc := apGet(s, alice, "/", activityJSON).Body.String()
	var d struct {
		AlsoKnownAs []string
		MovedTo     string
	}
	json.Unmarshal([]byte(doc), &d)
	if len(d.AlsoKnownAs) != 2 || d.AlsoKnownAs[0] != "https://mastodon.social/users/old" || d.MovedTo != "" {
		t.Errorf("actor: %s", doc)
	}
	// the profile page shows what was saved, so that saving again does not take it away
	if page := send(s, "GET", alice, "/profile", cookie, nil).Body.String(); !strings.Contains(page, ">https://mastodon.social/users/old\n"+rem.srv.URL+"/users/carol</textarea>") {
		t.Error("the profile page does not show the accounts that were saved")
	}
	if c := move("not an address", ""); c != 400 {
		t.Errorf("a bad address: %d", c)
	}

	// moving to an account that does not list this one is refused, and nobody is told
	if c := move("", rem.srv.URL+"/users/carol"); c != 400 {
		t.Errorf("a move to an account that does not agree: %d", c)
	}
	flush(s)
	nothing(t, rem, "a refused move")
	rem.setAlso(id)
	if c := move("", rem.srv.URL+"/users/carol"); c != 303 {
		t.Fatalf("move: %d", c)
	}
	d.AlsoKnownAs, d.MovedTo = nil, ""
	json.Unmarshal([]byte(apGet(s, alice, "/", activityJSON).Body.String()), &d)
	if d.MovedTo != rem.srv.URL+"/users/carol" || len(d.AlsoKnownAs) != 0 {
		t.Errorf("actor after the move: %+v", d)
	}
	flush(s)
	_, body := take(t, rem)
	var m struct{ Type, Actor, Object, Target string }
	json.Unmarshal(body, &m)
	if m.Type != "Move" || m.Actor != id || m.Object != id || m.Target != rem.srv.URL+"/users/carol" {
		t.Errorf("move: %s", body)
	}
	if page := send(s, "GET", alice, "/profile", cookie, nil).Body.String(); !strings.Contains(page, `name="moved_to" value="`+rem.srv.URL+`/users/carol"`) {
		t.Error("the profile page does not show where the account moved to")
	}
	// saving again does not tell them again
	move("", rem.srv.URL+"/users/carol")
	flush(s)
	nothing(t, rem, "the same move saved twice")
}

func TestAMoveOfAnAccountThatIsFollowedIsFollowedAlong(t *testing.T) {
	a, _ := testKeys(t)
	s, cookie := inboxServer(t)
	rem := newRemote(t, a)
	bobPosts(t, rem)
	handle := "@bob@" + strings.TrimPrefix(rem.srv.URL, "http://")
	send(s, "POST", alice, "/following", cookie, url.Values{"url": {handle}})
	flush(s)
	take(t, rem) // the Follow of bob
	carol := rem.srv.URL + "/users/carol"
	mv := func() []byte {
		b, _ := json.Marshal(map[string]any{"type": "Move", "actor": rem.actor(), "object": rem.actor(), "target": carol})
		return b
	}
	sp := s.space("alice")
	following := func(actor string) bool { _, err := sp.APFollowingGet(sp.UID(), actor); return err == nil }

	// carol does not say she is bob: nothing changes
	if w := rem.post(s, mv(), a); w.Code != 202 {
		t.Fatalf("move: %d", w.Code)
	}
	s.WaitFederation()
	if !following(rem.actor()) || following(carol) {
		t.Fatal("a move that the new account does not agree to was followed")
	}
	// she does: bob is unfollowed (Undo sent), carol followed (Follow sent)
	rem.setAlso(rem.actor())
	rem.post(s, mv(), a)
	s.WaitFederation()
	if following(rem.actor()) || !following(carol) {
		t.Fatalf("after the move: bob %v carol %v", following(rem.actor()), following(carol))
	}
	flush(s)
	kinds := map[string]bool{}
	for i := 0; i < 2; i++ {
		_, body := take(t, rem)
		var x struct{ Type string }
		json.Unmarshal(body, &x)
		kinds[x.Type] = true
	}
	if !kinds["Follow"] || !kinds["Undo"] {
		t.Errorf("sent: %v", kinds)
	}
}
