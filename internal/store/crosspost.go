package store

import (
	"database/sql"
	"errors"
	"time"
)

// Crossposting: an account may send a copy of its new posts to another network, with a link back. What is kept here is
// where to send and how to sign in (the secret is an app password, which the account holder made for this and can
// revoke there), and for each post the address of its copy, so that a removal can follow.

// spaceV13 adds the networks an account crossposts to, and the copies it has made. The tables have no key beyond their
// number and no index, so each takes one page in an empty file (the test of the size of an empty file has little room
// left); one row to a network and one to a post and network is kept by the code, and a file holds one account.
func spaceV13(tx *sql.Tx) error {
	_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS xpost_account (
  id INTEGER PRIMARY KEY,
  user_id INTEGER NOT NULL REFERENCES users(id),
  network TEXT NOT NULL,
  server TEXT NOT NULL DEFAULT '',
  identifier TEXT NOT NULL,
  secret TEXT NOT NULL DEFAULT '',
  auto INTEGER NOT NULL DEFAULT 1,
  note TEXT NOT NULL DEFAULT '',
  created INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS xpost_copy (
  id INTEGER PRIMARY KEY,
  user_id INTEGER NOT NULL REFERENCES users(id),
  post_id INTEGER NOT NULL,
  network TEXT NOT NULL,
  uri TEXT NOT NULL,
  cid TEXT NOT NULL DEFAULT '',
  created INTEGER NOT NULL
)`)
	return err
}

// spaceV14 keeps the identity (a DID on Bluesky) that the handle was found to belong to, so that signing in goes on
// working when the handle is changed.
func spaceV14(tx *sql.Tx) error {
	var have int // a file that was put back to an older version has the column already
	if err := tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('xpost_account') WHERE name='did'`).Scan(&have); err != nil || have > 0 {
		return err
	}
	_, err := tx.Exec(`ALTER TABLE xpost_account ADD COLUMN did TEXT NOT NULL DEFAULT ''`)
	return err
}

// XAccount is where an account sends its posts on one network.
type XAccount struct {
	Network    string
	Server     string // the address of the network's server for this account (a Bluesky PDS)
	Identifier string // the handle, as it was last known
	DID        string // the identity the handle belonged to when it was connected: what signs in, so a new handle does not matter
	Secret     string // an app password; empty in an export
	Auto       bool   // send new posts without being asked each time
	Note       string // what happened the last time something was sent
	Created    time.Time
}

// XPostAccount returns the account's setup for a network, or ErrNotFound.
func (s *Space) XPostAccount(userID int64, network string) (*XAccount, error) {
	a := &XAccount{Network: network}
	var auto int
	var created int64
	err := s.db.QueryRow(`SELECT server,identifier,did,secret,auto,note,created FROM xpost_account WHERE user_id=? AND network=?`, userID, network).
		Scan(&a.Server, &a.Identifier, &a.DID, &a.Secret, &auto, &a.Note, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	a.Auto, a.Created = auto != 0, time.Unix(created, 0)
	return a, nil
}

// XPostSave stores the setup. An empty secret keeps the one there is.
func (s *Space) XPostSave(userID int64, a XAccount) error {
	auto := 0
	if a.Auto {
		auto = 1
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if a.Secret == "" {
		tx.QueryRow(`SELECT secret FROM xpost_account WHERE user_id=? AND network=?`, userID, a.Network).Scan(&a.Secret)
	}
	if _, err := tx.Exec(`DELETE FROM xpost_account WHERE user_id=? AND network=?`, userID, a.Network); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO xpost_account(user_id,network,server,identifier,did,secret,auto,created) VALUES(?,?,?,?,?,?,?,?)`,
		userID, a.Network, a.Server, a.Identifier, a.DID, a.Secret, auto, time.Now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// XPostNote records what happened the last time something was sent.
func (s *Space) XPostNote(userID int64, network, note string) {
	s.db.Exec(`UPDATE xpost_account SET note=? WHERE user_id=? AND network=?`, note, userID, network)
}

// XPostRemove forgets the setup, including the secret. The copies stay known, so a removal can still be matched.
func (s *Space) XPostRemove(userID int64, network string) error {
	_, err := s.db.Exec(`DELETE FROM xpost_account WHERE user_id=? AND network=?`, userID, network)
	return err
}

// XCopy is a post's copy on a network.
type XCopy struct{ URI, CID string }

// XPostCopy returns the copy of a post on a network, or ErrNotFound.
func (s *Space) XPostCopy(userID, postID int64, network string) (*XCopy, error) {
	c := &XCopy{}
	err := s.db.QueryRow(`SELECT uri,cid FROM xpost_copy WHERE user_id=? AND post_id=? AND network=?`, userID, postID, network).Scan(&c.URI, &c.CID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return c, err
}

// XPostSetCopy keeps where a post's copy is.
func (s *Space) XPostSetCopy(userID, postID int64, network, uri, cid string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM xpost_copy WHERE user_id=? AND post_id=? AND network=?`, userID, postID, network); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO xpost_copy(user_id,post_id,network,uri,cid,created) VALUES(?,?,?,?,?,?)`,
		userID, postID, network, uri, cid, time.Now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// XPostDropCopy forgets a copy, after it was removed there.
func (s *Space) XPostDropCopy(userID, postID int64, network string) error {
	_, err := s.db.Exec(`DELETE FROM xpost_copy WHERE user_id=? AND post_id=? AND network=?`, userID, postID, network)
	return err
}

// RemoveRepliesFrom removes the replies to a post whose address starts with prefix: what came from a network whose copy
// of the post is gone.
func (s *Space) RemoveRepliesFrom(postID int64, prefix string) {
	s.db.Exec(`DELETE FROM replies WHERE post_id=? AND substr(source,1,?)=?`, postID, len(prefix), prefix)
	s.db.Exec(`DELETE FROM likes_in WHERE post_id=? AND substr(source,1,?)=?`, postID, len(prefix), prefix)
}

// XPostHandle records the handle the account has now.
func (s *Space) XPostHandle(userID int64, network, handle string) {
	s.db.Exec(`UPDATE xpost_account SET identifier=? WHERE user_id=? AND network=?`, handle, userID, network)
}
