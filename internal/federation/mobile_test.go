package federation

import (
	"testing"
	"time"
)

func TestMobileSelection(t *testing.T) {
	var session MobileSession
	suite := synthetic()
	a, b := suite.Samples["A"], suite.Samples["B"]
	first, second := a.Proof.Pair.Body, b.Proof.Pair.Body
	ca, cb := Candidate{encode(a.Proof), a.Trust}, Candidate{encode(b.Proof), b.Trust}
	now := time.Unix(start+60, 0)
	ctx, err := session.Select(t.Context(), first.Mesh, first.From.Signing, false, ca, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = session.Select(t.Context(), second.Mesh, second.To.Signing, false, cb, now); err == nil || ctx.Err() != nil {
		t.Fatal("requester allowed inbound or old selection lost")
	}
	other, err := session.Select(t.Context(), second.Mesh, second.To.Signing, true, cb, now)
	if err != nil || ctx.Err() == nil {
		t.Fatal("selection", err)
	}
	session.Withdraw(first.Mesh)
	if other.Err() != nil {
		t.Fatal("unrelated revocation")
	}
	session.Suspend()
	if other.Err() == nil {
		t.Fatal("live in background")
	}
	if _, err = session.Select(t.Context(), first.Mesh, first.From.Signing, false, ca, now.Add(time.Hour)); err == nil {
		t.Fatal("stale permission on wake")
	}
}
