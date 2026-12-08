package core

import (
	"time"

	"github.com/rubixchain/rubixgoplatform/constants"
	"github.com/rubixchain/rubixgoplatform/types"
)

// recoveryDeadline returns the Unix time, in seconds, at which a session
// whose request has the given epoch moves to state: SyncOpen when the commit
// window closes, SyncClosed when the sync window closes. Both include the
// grace period for clock drift (Q6).
func recoveryDeadline(requestEpoch int64, state int) int64 {
	at := requestEpoch + constants.RecoveryWindow_CommitSeconds + constants.RecoveryWindow_GraceSeconds
	if state == constants.RecoveryState_SyncClosed {
		at += constants.RecoveryWindow_SyncSeconds
	}
	return at
}

// syncClosesAt is when the sync window of s closes, given its ephemeral NFT
// chain. If any fullnode published a commitment for a missing quorum, the
// sync window closes RecoveryWindow_MissingQuorumSeconds later, like the
// fullnodes' delivery. Every node reads the same chain, so all agree.
func syncClosesAt(s *types.RecoverySession, chain []types.RecoveryTx) int64 {
	at := recoveryDeadline(s.RequestEpoch, constants.RecoveryState_SyncClosed)
	if len(collectMissingQuorumCommitments(chain, s.UserDID)) > 0 {
		at += constants.RecoveryWindow_MissingQuorumSeconds
	}
	return at
}

// recoverySyncClosesAt is syncClosesAt with the chain read from this node. If
// the chain cannot be read it returns the deadline without the extension.
func (c *Core) recoverySyncClosesAt(s *types.RecoverySession) int64 {
	chain, err := c.recoveryChain(s.EphemeralNFTID)
	if err != nil {
		c.log.Error("Failed to read the ephemeral NFT chain", "request_txn_id", s.RequestID, "err", err)
	}
	return syncClosesAt(s, chain)
}

// scheduleRecoveryDeadlines starts a timer for each window of s that has not
// closed yet. A deadline already in the past fires at once, so a session
// restored after a restart catches up.
func (c *Core) scheduleRecoveryDeadlines(s *types.RecoverySession) {
	now := time.Now().Unix()
	for _, state := range []int{constants.RecoveryState_SyncOpen, constants.RecoveryState_SyncClosed} {
		if s.State >= state {
			continue
		}
		requestID, to := s.RequestID, state
		delay := time.Duration(recoveryDeadline(s.RequestEpoch, to)-now) * time.Second
		if delay < 0 {
			delay = 0
		}
		time.AfterFunc(delay, func() { c.closeRecoveryWindow(requestID, to) })
	}
}

// closeRecoveryWindow moves a session to SyncOpen or SyncClosed when its
// deadline passes. It changes nothing if the session is already at or past
// that state, or is blocked. Closing the commit window starts the fullnode
// audit and the quorum's chain delivery; closing the sync window starts the
// user's verification. A sync window extended for missing quorums is closed
// when the extension ends.
func (c *Core) closeRecoveryWindow(requestID string, to int) {
	// After a restart both timers can fire at once. Close the commit window
	// first, so the audit is not skipped when the sync deadline wins.
	if to == constants.RecoveryState_SyncClosed {
		c.closeRecoveryWindow(requestID, constants.RecoveryState_SyncOpen)
		s, err := c.w.GetRecoverySession(requestID)
		if err != nil {
			c.log.Error("Failed to close recovery window", "request_txn_id", requestID, "state", to, "err", err)
			return
		}
		if s != nil {
			if left := c.recoverySyncClosesAt(s) - time.Now().Unix(); left > 0 {
				time.AfterFunc(time.Duration(left)*time.Second, func() { c.closeRecoveryWindow(requestID, to) })
				return
			}
		}
	}
	advanced, err := c.w.AdvanceRecoverySession(requestID, to)
	if err != nil {
		c.log.Error("Failed to close recovery window", "request_txn_id", requestID, "state", to, "err", err)
		return
	}
	if !advanced {
		return
	}
	if to == constants.RecoveryState_SyncOpen {
		c.log.Info("Recovery commit window closed", "request_txn_id", requestID)
		c.auditRecoveryCommitments(requestID)
		c.deliverRecoveryChains(requestID)
	} else {
		c.log.Info("Recovery sync window closed", "request_txn_id", requestID)
		c.verifyRecovery(requestID)
	}
}

// restoreRecoverySessions resubscribes to the ephemeral NFT of every open
// session and restarts its deadline timers. It runs at startup, because
// subscriptions and timers do not survive a restart.
func (c *Core) restoreRecoverySessions() {
	sessions, err := c.w.GetOpenRecoverySessions()
	if err != nil {
		c.log.Error("Failed to restore recovery sessions", "err", err)
		return
	}
	for _, s := range sessions {
		c.subscribeRecoveryTopic(s.EphemeralNFTID)
		c.scheduleRecoveryDeadlines(s)
	}
	if len(sessions) > 0 {
		c.log.Info("Recovery sessions restored", "count", len(sessions))
	}
}
