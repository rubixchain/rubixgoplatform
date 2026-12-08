package core

import (
	"fmt"
	"sort"

	"github.com/rubixchain/rubixgoplatform/constants"
	"github.com/rubixchain/rubixgoplatform/core/recoverycommit"
	"github.com/rubixchain/rubixgoplatform/types"
)

// verifyRecovery runs on the user's node when a session's sync window closes.
// It checks every published quorum, unpledged and missing-quorum commitment
// against the chains delivered for it and stores the result [R12].
func (c *Core) verifyRecovery(requestID string) {
	session, err := c.w.GetRecoverySession(requestID)
	if err != nil || session == nil || session.Role != constants.RecoveryRole_User {
		if err != nil {
			c.log.Error("Recovery verification: failed to read session", "request_txn_id", requestID, "err", err)
		}
		return
	}
	v, err := c.recoveryVerification(session)
	if err != nil {
		c.log.Error("Recovery verification failed", "request_txn_id", requestID, "err", err)
		return
	}
	matched := 0
	for _, chk := range v.Checks {
		if chk.Match {
			matched++
		}
	}
	c.log.Info("Recovery deliveries verified", "request_txn_id", requestID, "committers", len(v.Checks), "matched", matched)
}

// recoveryVerification returns the stored verification of session, or runs
// and stores it if there is none yet.
func (c *Core) recoveryVerification(session *types.RecoverySession) (*types.RecoveryVerification, error) {
	v, err := c.w.GetRecoveryVerification(session.RequestID)
	if err != nil || v != nil {
		return v, err
	}
	chain, err := c.recoveryChain(session.EphemeralNFTID)
	if err != nil {
		return nil, fmt.Errorf("failed to read the ephemeral NFT chain: %w", err)
	}
	deliveries, err := c.w.GetRecoveryDeliveryChains(session.RequestID)
	if err != nil {
		return nil, err
	}
	v = &types.RecoveryVerification{
		RequestID: session.RequestID,
		UserDID:   session.UserDID,
		Checks: verifyRecoveryDeliveries(session.RequestID, session.UserDID,
			collectRecoveryCommitments(chain, session.UserDID),
			collectUnpledgedCommitments(chain, session.UserDID),
			collectMissingQuorumCommitments(chain, session.UserDID), deliveries),
	}
	if err := c.w.SaveRecoveryVerification(v); err != nil {
		return nil, err
	}
	return v, nil
}

// verifyRecoveryDeliveries rebuilds each published commitment, quorum
// commitments as quorum ones, unpledged and missing-quorum commitments as
// fullnode ones, from the chains delivered for it and compares the two. A
// fullnode's commitment is checked against the set it delivered for it, or,
// if it delivered none, against the set of another fullnode that published
// the same root for the same tokens: matching fullnodes leave the delivery to
// the first of them. A commitment with tokens and no delivery fails; one with
// no tokens needs no delivery. The rebuilt commitment takes the request ID
// and user DID from the session and its committer type from the message
// type, so a commitment naming another request or the wrong committer type
// fails. Checks are sorted by committer DID.
func verifyRecoveryDeliveries(requestID, userDID string, quorum, unpledged, missing []types.RecoveryCommitment, deliveries map[string]*types.RecoveryDelivery) []types.RecoveryDeliveryCheck {
	type entry struct {
		pub   types.RecoveryCommitment
		build func(requestID, userDID, committerDID string, tokens []types.RecoveryTokenCommitment) (*types.RecoveryCommitmentTree, error)
		group []types.RecoveryCommitment // fullnode commitments for the same tokens
	}
	entries := make([]entry, 0, len(quorum)+len(unpledged)+len(missing))
	for _, pub := range quorum {
		entries = append(entries, entry{pub: pub, build: recoverycommit.BuildQuorumCommitment})
	}
	for _, pub := range unpledged {
		entries = append(entries, entry{pub: pub, build: recoverycommit.BuildUnpledgedCommitment, group: unpledged})
	}
	for _, pub := range missing {
		quorumDID := pub.QuorumDID
		build := func(requestID, userDID, committerDID string, tokens []types.RecoveryTokenCommitment) (*types.RecoveryCommitmentTree, error) {
			return recoverycommit.BuildMissingQuorumCommitment(requestID, userDID, committerDID, quorumDID, tokens)
		}
		entries = append(entries, entry{pub: pub, build: build, group: missing})
	}

	checks := make([]types.RecoveryDeliveryCheck, 0, len(entries))
	for _, e := range entries {
		pub := e.pub
		chk := types.RecoveryDeliveryCheck{CommitterDID: pub.CommitterDID, Published: pub}
		chains, ok := deliveredSet(deliveries[pub.CommitterDID], pub.QuorumDID)
		for _, other := range e.group {
			if ok || pub.TokenCount == 0 {
				break
			}
			if other.CommitterDID == pub.CommitterDID || other.QuorumDID != pub.QuorumDID ||
				other.Root != pub.Root || other.TokenCount != pub.TokenCount {
				continue
			}
			if chains, ok = deliveredSet(deliveries[other.CommitterDID], other.QuorumDID); ok {
				chk.DeliveredBy = other.CommitterDID
			}
		}
		if !ok && pub.TokenCount != 0 {
			chk.Mismatches = []string{"no chains delivered"}
			checks = append(checks, chk)
			continue
		}
		recomputed, err := recomputeRecoveryCommitment(e.build, requestID, userDID, pub.CommitterDID, chains)
		if err != nil {
			chk.Mismatches = []string{err.Error()}
			checks = append(checks, chk)
			continue
		}
		chk.Recomputed = recomputed
		chk.Mismatches = recoverycommit.CompareCommitments(*recomputed, pub)
		chk.Match = len(chk.Mismatches) == 0
		checks = append(checks, chk)
	}
	sort.SliceStable(checks, func(i, j int) bool { return checks[i].CommitterDID < checks[j].CommitterDID })
	return checks
}

// deliveredSet returns the chains a committer delivered for one of its
// commitments: the one for missing quorum quorumDID, or its own commitment
// when quorumDID is "". ok is false when it delivered nothing for it.
func deliveredSet(d *types.RecoveryDelivery, quorumDID string) (map[string][]types.TransactionWithRole, bool) {
	if d == nil {
		return nil, false
	}
	set := make(map[string][]types.TransactionWithRole)
	if quorumDID != "" {
		tokenIDs, ok := d.MissingQuorums[quorumDID]
		if !ok {
			return nil, false
		}
		for _, tokenID := range tokenIDs {
			if chain, ok := d.Chains[tokenID]; ok {
				set[tokenID] = chain
			}
		}
		return set, true
	}
	if len(d.MissingQuorums) == 0 {
		return d.Chains, true
	}
	forMissing := make(map[string]bool)
	for _, tokenIDs := range d.MissingQuorums {
		for _, tokenID := range tokenIDs {
			forMissing[tokenID] = true
		}
	}
	for tokenID, chain := range d.Chains {
		if !forMissing[tokenID] {
			set[tokenID] = chain
		}
	}
	// A fullnode that delivered only for missing quorums left its own set to
	// another fullnode.
	return set, len(set) > 0
}

// recomputeRecoveryCommitment hashes the delivered chains the way the
// committer hashed its own (every transaction of each token's chain, in chain
// order) and builds the commitment with build, which is
// recoverycommit.BuildQuorumCommitment or BuildUnpledgedCommitment.
func recomputeRecoveryCommitment(build func(requestID, userDID, committerDID string, tokens []types.RecoveryTokenCommitment) (*types.RecoveryCommitmentTree, error), requestID, userDID, committerDID string, chains map[string][]types.TransactionWithRole) (*types.RecoveryCommitment, error) {
	tokens := make([]types.RecoveryTokenCommitment, 0, len(chains))
	for tokenID, txs := range chains {
		ids := make([]string, len(txs))
		for i, tx := range txs {
			ids[i] = tx.Tx.ID
		}
		tc, err := recoverycommit.BuildTokenCommitment(tokenID, ids)
		if err != nil {
			return nil, fmt.Errorf("token %s: %w", tokenID, err)
		}
		tokens = append(tokens, tc)
	}
	tree, err := build(requestID, userDID, committerDID, tokens)
	if err != nil {
		return nil, err
	}
	return &tree.Commitment, nil
}
