package core

import (
	"testing"

	"github.com/rubixchain/rubixgoplatform/core/recoverycommit"
	"github.com/rubixchain/rubixgoplatform/types"
	"github.com/rubixchain/rubixgoplatform/types/models"
)

func rvChain(ids ...string) []types.TransactionWithRole {
	txs := make([]types.TransactionWithRole, len(ids))
	for i, id := range ids {
		txs[i] = types.TransactionWithRole{Tx: models.Transactions{ID: id}}
	}
	return txs
}

func TestVerifyRecoveryDeliveries(t *testing.T) {
	const req, user, q1, q2, fn = "req", "user", "q1", "q2", "fn"
	honest := map[string][]types.TransactionWithRole{
		"t1": rvChain("a", "b"),
		"t2": rvChain("c"),
	}
	t1, err := recoverycommit.BuildTokenCommitment("t1", []string{"a", "b"})
	if err != nil {
		t.Fatal(err)
	}
	t2, err := recoverycommit.BuildTokenCommitment("t2", []string{"c"})
	if err != nil {
		t.Fatal(err)
	}
	tokens := []types.RecoveryTokenCommitment{t1, t2}
	quorumTree, err := recoverycommit.BuildQuorumCommitment(req, user, q1, tokens)
	if err != nil {
		t.Fatal(err)
	}
	pub := quorumTree.Commitment
	unpledgedTree, err := recoverycommit.BuildUnpledgedCommitment(req, user, fn, tokens)
	if err != nil {
		t.Fatal(err)
	}
	emptyTree, err := recoverycommit.BuildUnpledgedCommitment(req, user, fn, nil)
	if err != nil {
		t.Fatal(err)
	}

	otherReq := pub
	otherReq.RequestID = "other"

	cases := []struct {
		name      string
		published types.RecoveryCommitment
		unpledged bool // published as an unpledged message
		delivered map[string][]types.TransactionWithRole
		match     bool
	}{
		{"matching", pub, false, honest, true},
		{"missing token", pub, false, map[string][]types.TransactionWithRole{"t1": honest["t1"]}, false},
		{"extra token", pub, false, map[string][]types.TransactionWithRole{"t1": honest["t1"], "t2": honest["t2"], "t3": rvChain("d")}, false},
		{"altered transaction", pub, false, map[string][]types.TransactionWithRole{"t1": rvChain("a", "x"), "t2": honest["t2"]}, false},
		{"commitment for another request", otherReq, false, honest, false},
		{"no delivery", pub, false, nil, false},
		{"fullnode matching", unpledgedTree.Commitment, true, honest, true},
		{"fullnode no delivery", unpledgedTree.Commitment, true, nil, false},
		{"fullnode with no tokens and no delivery", emptyTree.Commitment, true, nil, true},
		{"quorum commitment published as unpledged", pub, true, honest, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deliveries := map[string]*types.RecoveryDelivery{}
			if tc.delivered != nil {
				deliveries[tc.published.CommitterDID] = &types.RecoveryDelivery{Chains: tc.delivered}
			}
			var quorum, unpledged []types.RecoveryCommitment
			if tc.unpledged {
				unpledged = []types.RecoveryCommitment{tc.published}
			} else {
				quorum = []types.RecoveryCommitment{tc.published}
			}
			checks := verifyRecoveryDeliveries(req, user, quorum, unpledged, nil, deliveries)
			if len(checks) != 1 {
				t.Fatalf("got %d checks, want 1", len(checks))
			}
			if checks[0].Match != tc.match {
				t.Fatalf("match = %v, want %v (mismatches %v)", checks[0].Match, tc.match, checks[0].Mismatches)
			}
			if !tc.match && len(checks[0].Mismatches) == 0 {
				t.Fatal("a failed check must say why")
			}
		})
	}

	// A delivery from one committer is not used for another's commitment.
	other := pub
	other.CommitterDID = q2
	checks := verifyRecoveryDeliveries(req, user, []types.RecoveryCommitment{other}, nil, nil,
		map[string]*types.RecoveryDelivery{q1: {Chains: honest}})
	if checks[0].Match {
		t.Fatal("q2's commitment matched q1's delivery")
	}
}

// Two fullnodes publish the same unpledged root and the same root for a
// missing quorum q9. The first, fn, delivers both sets in one delivery; fn2
// delivers nothing, so its commitments are checked against fn's sets.
func TestVerifyFullnodeDeliveries(t *testing.T) {
	const req, user, fn, fn2, q9 = "req", "user", "fn", "fn2", "q9"
	token := func(id string, txIDs ...string) types.RecoveryTokenCommitment {
		tc, err := recoverycommit.BuildTokenCommitment(id, txIDs)
		if err != nil {
			t.Fatal(err)
		}
		return tc
	}
	free := []types.RecoveryTokenCommitment{token("t1", "a")}
	pledged := []types.RecoveryTokenCommitment{token("t2", "b")}
	unpledged := func(did string) types.RecoveryCommitment {
		tree, err := recoverycommit.BuildUnpledgedCommitment(req, user, did, free)
		if err != nil {
			t.Fatal(err)
		}
		return tree.Commitment
	}
	forQ9 := func(did string) types.RecoveryCommitment {
		tree, err := recoverycommit.BuildMissingQuorumCommitment(req, user, did, q9, pledged)
		if err != nil {
			t.Fatal(err)
		}
		return tree.Commitment
	}
	delivery := &types.RecoveryDelivery{
		Chains:         map[string][]types.TransactionWithRole{"t1": rvChain("a"), "t2": rvChain("b")},
		MissingQuorums: map[string][]string{q9: {"t2"}},
	}
	unpledgedList := []types.RecoveryCommitment{unpledged(fn), unpledged(fn2)}
	missingList := []types.RecoveryCommitment{forQ9(fn), forQ9(fn2)}

	checks := verifyRecoveryDeliveries(req, user, nil, unpledgedList, missingList, map[string]*types.RecoveryDelivery{fn: delivery})
	if len(checks) != 4 {
		t.Fatalf("got %d checks, want 4", len(checks))
	}
	for _, chk := range checks {
		if !chk.Match {
			t.Fatalf("%s (quorum %q) did not match: %v", chk.CommitterDID, chk.Published.QuorumDID, chk.Mismatches)
		}
		if want := map[string]string{fn: "", fn2: fn}[chk.CommitterDID]; chk.DeliveredBy != want {
			t.Fatalf("%s: delivered_by = %q, want %q", chk.CommitterDID, chk.DeliveredBy, want)
		}
	}

	// fn2 published a different root for q9, so fn's delivery does not cover it.
	missingList[1].Root = unpledgedList[0].Root
	checks = verifyRecoveryDeliveries(req, user, nil, nil, missingList, map[string]*types.RecoveryDelivery{fn: delivery})
	for _, chk := range checks {
		if chk.CommitterDID == fn2 && chk.Match {
			t.Fatal("fn2's differing commitment matched without its own delivery")
		}
	}
}
