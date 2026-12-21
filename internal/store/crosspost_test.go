package store

import (
	"bytes"
	"testing"
)

// The app password is a secret that lets whoever has it post as the account on Bluesky, so an export, which is meant to
// be kept and sent, leaves it out. The account's own file keeps it, which is how it goes on working.
func TestTheAppPasswordIsLeftOutOfAnExport(t *testing.T) {
	_, alice, _ := twoUsers(t)
	const secret = "abcd-efgh-ijkl-mnop"
	if err := alice.XPostSave(alice.UID(), XAccount{Network: "bluesky", Identifier: "alice.test", Secret: secret, Auto: true}); err != nil {
		t.Fatal(err)
	}
	if a, err := alice.XPostAccount(alice.UID(), "bluesky"); err != nil || a.Secret != secret || !a.Auto {
		t.Fatalf("not kept: %+v %v", a, err)
	}
	// saving again with no new secret keeps the one there is; a new one replaces it
	alice.XPostSave(alice.UID(), XAccount{Network: "bluesky", Identifier: "alice.test"})
	if a, _ := alice.XPostAccount(alice.UID(), "bluesky"); a.Secret != secret || a.Auto {
		t.Errorf("kept: %+v", a)
	}
	files := unzip(t, exportBytes(t, alice))
	if bytes.Contains(files["user.db"], []byte(secret)) {
		t.Error("the app password is in the export")
	}
	if a, _ := alice.XPostAccount(alice.UID(), "bluesky"); a.Secret != secret {
		t.Error("the export took it from the account's own file")
	}
}
