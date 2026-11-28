package web

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/hbroek/weft/internal/store"
)

// ActivityPub, phase 6: moving. An account lists the accounts it was before (alsoKnownAs) so that people there can
// move to it, and names the account it has gone to (movedTo), which sends a Move to its followers. A Move that
// arrives from an account that is followed here, or follows here, is acted on once the new account says it is the old
// one too: the new one is followed in its place, or the old follower is dropped (the new account follows by itself).

const maxAlsoKnownAs = 5

func sameActor(a, b string) bool { return strings.TrimSuffix(a, "/") == strings.TrimSuffix(b, "/") }

func containsActor(list []string, id string) bool {
	for _, x := range list {
		if sameActor(x, id) {
			return true
		}
	}
	return false
}

// apMove saves who the account is also, and who it has moved to.
func (s *Server) apMove(w http.ResponseWriter, r *http.Request, q *req) {
	if !s.cfg.ActivityPub {
		http.NotFound(w, r)
		return
	}
	if !s.requireOwner(w, r, q) {
		return
	}
	a, err := q.sp.APAccount(q.host.ID)
	if err != nil || !a.Enabled {
		http.Error(w, "Switch ActivityPub on first.", http.StatusConflict)
		return
	}
	fail := func(msg string) {
		s.renderProfile(w, r, q, http.StatusBadRequest, msg, q.host.Display, q.host.Bio, q.host.Avatar)
	}
	var also []string
	for _, l := range strings.Fields(r.FormValue("also_known_as")) {
		if !httpsOrHTTP(l) || sameActor(l, a.Actor) || containsActor(also, l) {
			fail("An account that is also you has to be a full address, such as https://mastodon.social/users/name, and not this one.")
			return
		}
		also = append(also, l)
	}
	if len(also) > maxAlsoKnownAs {
		fail("At most five accounts.")
		return
	}
	to := strings.TrimSpace(r.FormValue("moved_to"))
	if to != "" && !httpsOrHTTP(to) {
		fail("The account you moved to has to be a full address, such as https://other.example/users/name.")
		return
	}
	if to != "" && !sameActor(to, a.MovedTo) { // a new destination: it has to agree before anybody is told
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		d, err := s.actorDoc(ctx, a, to)
		if err != nil {
			fail("Could not read that account: " + err.Error())
			return
		}
		if !containsActor(toList(d.AlsoKnownAs), a.Actor) {
			fail("That account does not list " + a.Actor + " among the accounts that are also it. Add it there first, then save again.")
			return
		}
		to = d.ID
	}
	if err := q.sp.APSetAlsoKnownAs(q.host.ID, also); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if to == "" || !sameActor(to, a.MovedTo) {
		if err := q.sp.APSetMovedTo(q.host.ID, to); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if to != "" {
			s.sendMove(q.sp, q.host.ID, a, to)
		}
	}
	http.Redirect(w, r, "/profile#fediverse", http.StatusSeeOther)
}

// sendMove tells the followers that the account is now at another address.
func (s *Server) sendMove(sp *store.Space, uid int64, a *store.APAccount, to string) {
	id := a.Actor + "#moves/" + idHash(to, time.Now().Format(time.RFC3339Nano))
	body, _ := json.Marshal(map[string]any{
		"@context": "https://www.w3.org/ns/activitystreams", "id": id, "type": "Move", "actor": a.Actor, "object": a.Actor,
		"target": to, "to": []string{a.Actor + "followers"},
	})
	if err := sp.APPutActivity(uid, id, 0, "Move", string(body)); err != nil {
		return
	}
	s.deliverToFollowers(sp, uid, id)
}

// apMoved acts on a Move from an account that the user follows or that follows the user.
func (s *Server) apMoved(q *req, a *store.APAccount, who *store.APActor, act activity) {
	to := idOf(act.Target)
	if idOf(act.Object) != who.ID || !httpsOrHTTP(to) || sameActor(to, who.ID) || isUs(to, a) {
		return
	}
	_, notFollowing := q.sp.APFollowingGet(q.host.ID, who.ID)
	followed := false
	if fs, err := q.sp.APFollowers(q.host.ID, 0); err == nil {
		for _, f := range fs {
			followed = followed || f.Actor == who.ID
		}
	}
	if notFollowing != nil && !followed {
		return // nothing to do for an account with no tie to this one
	}
	name := q.host.Name
	s.apWG.Add(1)
	go func() {
		defer s.apWG.Done()
		sp, release, err := s.st.Space(name)
		if err != nil {
			return
		}
		defer release()
		u, err := sp.User()
		if err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		defer cancel()
		// the new account has to say that it is the old one too, or anybody could move anybody
		d, err := s.actorDoc(ctx, a, to)
		if err != nil || !containsActor(toList(d.AlsoKnownAs), who.ID) {
			log.Printf("activitypub: the move of %s to %s is not confirmed by the new account", who.ID, to)
			return
		}
		if _, err := sp.APFollowingGet(u.ID, who.ID); err == nil {
			if _, err := s.followActorAt(ctx, sp, u.ID, a, d.ID); err != nil {
				log.Printf("activitypub: could not follow %s after the move: %v", d.ID, err)
				return
			}
			s.unfollow(sp, who.ID)
		}
		sp.APRemoveFollower(u.ID, who.ID, "") // the new account asks to follow by itself
	}()
}
