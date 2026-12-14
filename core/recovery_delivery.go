package core

import (
	"fmt"
	"net/http"
	"time"

	"github.com/rubixchain/rubixgoplatform/constants"
	"github.com/rubixchain/rubixgoplatform/types"
	"github.com/rubixchain/rubixgoplatform/types/models"
	"github.com/rubixchain/rubixgoplatform/util"
	"github.com/rubixchain/rubixgoplatform/wrapper/ensweb"
)

// deliverRecoveryChains runs on a quorum when a session's commit window
// closes. Each quorum DID on this node that published a commitment sends the
// user a signed RecoveryChainsNotice on its own endpoint, the way a sender
// notifies a receiver with send_tokens. The user then pulls the chains from
// this node with sync_transaction_chain. Fullnodes deliver with
// deliverFullnodeChains.
func (c *Core) deliverRecoveryChains(requestID string) {
	session, err := c.w.GetRecoverySession(requestID)
	if err != nil || session == nil || session.Role != constants.RecoveryRole_Quorum {
		if err != nil {
			c.log.Error("Recovery delivery: failed to read session", "request_txn_id", requestID, "err", err)
		}
		return
	}
	trees, err := c.w.GetRecoveryCommitmentTrees(requestID)
	if err != nil {
		c.log.Error("Recovery delivery: failed to read commitments", "request_txn_id", requestID, "err", err)
		return
	}
	for _, tree := range trees {
		committerDID := tree.Commitment.CommitterDID
		if len(tree.Tokens) == 0 || tree.Commitment.CommitterType != constants.RecoveryCommitterType_Quorum {
			continue
		}
		dc := c.pqc[committerDID]
		if dc == nil {
			c.log.Error("Recovery delivery failed: quorum is not set up on this node", "request_txn_id", requestID, "committer_did", committerDID)
			continue
		}
		notice := &types.RecoveryChainsNotice{
			RequestID:       requestID,
			CommitterDID:    committerDID,
			CommitterType:   constants.RecoveryCommitterType_Quorum,
			CommitterPeerID: c.peerID,
			Tokens:          tree.Tokens,
		}
		if err := c.sendRecoveryChainsNotice(session.UserDID, dc, notice); err != nil {
			c.log.Error("Recovery delivery failed", "request_txn_id", requestID, "committer_did", committerDID, "err", err)
			continue
		}
		c.log.Info("Recovery chains delivered", "request_txn_id", requestID, "committer_did", committerDID, "token_count", len(tree.Tokens))
	}
}

// deliverFullnodeChains runs on a fullnode when it has compared the
// fullnodes' commitments: at commit close, or when the missing-quorum
// extension ends. For the unpledged tokens and for each missing quorum, it
// delivers this fullnode's set only if fullnodeDelivers says so. Everything
// it delivers goes in one notice, signed by the registered fullnode recovery
// DID; the user pulls the chains with recovery_fullnode_chains.
func (c *Core) deliverFullnodeChains(requestID string) {
	session, err := c.w.GetRecoverySession(requestID)
	if err != nil || session == nil || session.Role != constants.RecoveryRole_Fullnode {
		if err != nil {
			c.log.Error("Recovery delivery: failed to read session", "request_txn_id", requestID, "err", err)
		}
		return
	}
	c.fullnodeDCMu.RLock()
	dc := c.fullnodeDC
	c.fullnodeDCMu.RUnlock()
	if dc == nil {
		c.log.Error("Recovery delivery skipped: no fullnode recovery DID is registered", "request_txn_id", requestID)
		return
	}
	fullnodeDID := dc.GetDID()
	chain, err := c.recoveryChain(session.EphemeralNFTID)
	if err != nil {
		c.log.Error("Recovery delivery: failed to read the ephemeral NFT chain", "request_txn_id", requestID, "err", err)
		return
	}
	trees, err := c.w.GetRecoveryCommitmentTrees(requestID)
	if err != nil {
		c.log.Error("Recovery delivery: failed to read commitments", "request_txn_id", requestID, "err", err)
		return
	}
	unpledged := collectUnpledgedCommitments(chain, session.UserDID)
	missing := collectMissingQuorumCommitments(chain, session.UserDID)

	notice := &types.RecoveryChainsNotice{
		RequestID:       requestID,
		CommitterDID:    fullnodeDID,
		CommitterType:   constants.RecoveryCommitterType_Fullnode,
		CommitterPeerID: c.peerID,
	}
	count := 0
	for _, tree := range trees {
		quorumDID := tree.Commitment.QuorumDID
		if tree.Commitment.CommitterDID != fullnodeDID || len(tree.Tokens) == 0 {
			continue // an empty commitment needs no delivery
		}
		group := unpledged
		if quorumDID != "" {
			group = nil
			for _, cm := range missing {
				if cm.QuorumDID == quorumDID {
					group = append(group, cm)
				}
			}
		}
		deliver, agreed := fullnodeDelivers(group, fullnodeDID)
		if !agreed {
			c.log.Info("Fullnode commitments differ; every fullnode delivers its own set", "request_txn_id", requestID, "quorum_did", quorumDID)
		}
		if !deliver {
			continue
		}
		if quorumDID == "" {
			notice.Tokens = tree.Tokens
		} else {
			if notice.MissingQuorumTokens == nil {
				notice.MissingQuorumTokens = make(map[string][]types.RecoveryTokenCommitment)
			}
			notice.MissingQuorumTokens[quorumDID] = tree.Tokens
		}
		count += len(tree.Tokens)
	}
	if count == 0 {
		c.log.Info("Recovery delivery: nothing for this fullnode to deliver", "request_txn_id", requestID)
		return
	}
	if err := c.sendRecoveryChainsNotice(session.UserDID, dc, notice); err != nil {
		c.log.Error("Recovery delivery failed", "request_txn_id", requestID, "committer_did", fullnodeDID, "err", err)
		return
	}
	c.log.Info("Recovery chains delivered", "request_txn_id", requestID, "committer_did", fullnodeDID,
		"token_count", count, "missing_quorums", len(notice.MissingQuorumTokens))
}

// fullnodeDelivers decides whether fullnodeDID delivers its set of one group:
// the fullnodes' unpledged commitments, or their commitments for one missing
// quorum, in chain order. If every commitment in the group has the same root
// and token count, only the first publisher delivers. Otherwise every
// fullnode delivers its own set. A fullnode whose commitment is not in the
// group does not deliver. agreed reports whether the commitments matched.
func fullnodeDelivers(group []types.RecoveryCommitment, fullnodeDID string) (deliver, agreed bool) {
	agreed = true
	published := false
	for _, cm := range group {
		if cm.Root != group[0].Root || cm.TokenCount != group[0].TokenCount {
			agreed = false
		}
		if cm.CommitterDID == fullnodeDID {
			published = true
		}
	}
	if !published {
		return false, agreed
	}
	return !agreed || group[0].CommitterDID == fullnodeDID, agreed
}

// sendRecoveryChainsNotice signs notice with dc, the committer's DID, a quorum
// DID or the registered fullnode recovery DID, and sends it to userDID's node.
func (c *Core) sendRecoveryChainsNotice(userDID string, dc types.DIDCrypto, notice *types.RecoveryChainsNotice) error {
	if err := util.SignRecoveryChainsNotice(dc, notice); err != nil {
		return err
	}
	p, err := c.getPeer(userDID)
	if err != nil {
		return fmt.Errorf("user %s is not reachable: %w", userDID, err)
	}
	defer p.Close()
	var resp models.BasicResponse
	if err := p.SendJSONRequest("POST", APIRecoverySendTokens, nil, notice, &resp, true, 2*time.Minute); err != nil {
		return err
	}
	if !resp.Status {
		return fmt.Errorf("user rejected the notice: %s", resp.Message)
	}
	return nil
}

// RecoverySendTokens handles POST /rubix/v1/internal/recovery_send_tokens on
// the user's node: a committer's notice that its committed chains are ready.
func (c *Core) RecoverySendTokens(request *ensweb.Request) *ensweb.Result {
	resp := models.BasicResponse{Status: false}
	var notice types.RecoveryChainsNotice
	if err := c.l.ParseJSON(request, &notice); err != nil {
		resp.Message = "invalid recovery chains notice"
		return c.l.RenderJSON(request, &resp, http.StatusBadRequest)
	}
	if err := c.receiveRecoveryChains(&notice); err != nil {
		c.log.Info("Recovery chains notice rejected", "request_txn_id", notice.RequestID, "committer_did", notice.CommitterDID, "reason", err)
		resp.Message = err.Error()
		return c.l.RenderJSON(request, &resp, http.StatusBadRequest)
	}
	resp.Status = true
	resp.Message = "recovery chains received"
	return c.l.RenderJSON(request, &resp, http.StatusOK)
}

// receiveRecoveryChains checks a committer's notice, pulls the chains from the
// committer and stores them apart from the wallet. The notice is accepted
// only for this node's own recovery, inside the sync window, if it is signed
// by the committer DID and that DID published a commitment of the notice's
// committer type for the same number of tokens, for each set it lists: a
// quorum commitment for a quorum; for a fullnode, an unpledged commitment
// for its own tokens and a missing-quorum commitment for each missing quorum.
func (c *Core) receiveRecoveryChains(notice *types.RecoveryChainsNotice) error {
	session, err := c.w.GetRecoverySession(notice.RequestID)
	if err != nil {
		return err
	}
	if session == nil || session.Role != constants.RecoveryRole_User {
		return fmt.Errorf("no recovery of a local DID for request %s", notice.RequestID)
	}
	if session.State == constants.RecoveryState_Blocked {
		return fmt.Errorf("recovery is blocked")
	}
	// The committer sends when its commit window closes, so accept it from
	// the end of the commit window, without the grace period for clock drift.
	now := time.Now().Unix()
	if now < session.RequestEpoch+constants.RecoveryWindow_CommitSeconds ||
		now > c.recoverySyncClosesAt(session) {
		return fmt.Errorf("notice arrived outside the sync window")
	}
	var chainsAPI string
	switch notice.CommitterType {
	case constants.RecoveryCommitterType_Quorum:
		if len(notice.MissingQuorumTokens) > 0 {
			return fmt.Errorf("a quorum cannot deliver for missing quorums")
		}
		chainsAPI = APISyncTransactionChain
	case constants.RecoveryCommitterType_Fullnode:
		chainsAPI = APIRecoveryFullnodeChains
	default:
		return fmt.Errorf("unknown committer type %q", notice.CommitterType)
	}
	dc, err := c.SetupForienDID(notice.CommitterDID, "")
	if err != nil {
		return fmt.Errorf("failed to set up committer DID %s: %w", notice.CommitterDID, err)
	}
	if err := util.VerifyRecoveryChainsNotice(dc, notice); err != nil {
		return err
	}
	committerAddr := notice.CommitterPeerID + "." + notice.CommitterDID
	if err := c.checkRecoveryNoticeCommitment(session, notice, committerAddr); err != nil {
		return err
	}

	delivery := &types.RecoveryDelivery{}
	tokenIDs := make([]string, 0, len(notice.Tokens))
	for _, t := range notice.Tokens {
		tokenIDs = append(tokenIDs, t.TokenID)
	}
	committed := len(notice.Tokens)
	for quorumDID, tokens := range notice.MissingQuorumTokens {
		if delivery.MissingQuorums == nil {
			delivery.MissingQuorums = make(map[string][]string)
		}
		for _, t := range tokens {
			tokenIDs = append(tokenIDs, t.TokenID)
			delivery.MissingQuorums[quorumDID] = append(delivery.MissingQuorums[quorumDID], t.TokenID)
		}
		committed += len(tokens)
	}
	// Notices that arrive together wait here in turn rather than being
	// refused, so every committer's delivery is still pulled.
	c.recoveryDeliveryMu.Lock()
	defer c.recoveryDeliveryMu.Unlock()
	if delivery.Chains, err = c.fetchTransactionChains(committerAddr, chainsAPI, tokenIDs); err != nil {
		return err
	}
	saved, err := c.w.SaveRecoveryDelivery(notice.RequestID, notice.CommitterDID, delivery)
	if err != nil {
		return err
	}
	if saved {
		c.log.Info("Recovery chains stored", "request_txn_id", notice.RequestID, "committer_did", notice.CommitterDID,
			"committer_type", notice.CommitterType, "token_count", len(delivery.Chains), "committed_count", committed,
			"missing_quorums", len(notice.MissingQuorumTokens))
	}
	return nil
}

// checkRecoveryNoticeCommitment checks that, for each set the notice lists,
// notice.CommitterDID published a commitment for this request covering as
// many tokens: for its own tokens, a commitment of the notice's committer
// type; for each missing quorum, a missing-quorum commitment. If a commitment
// is not on the local ephemeral NFT chain, for example because its pubsub
// event was missed, the chain is synced from the committer once.
func (c *Core) checkRecoveryNoticeCommitment(session *types.RecoverySession, notice *types.RecoveryChainsNotice, committerAddr string) error {
	want := make(map[string]int, len(notice.MissingQuorumTokens)+1) // by quorum DID, "" for the committer's own set
	if len(notice.Tokens) > 0 {
		want[""] = len(notice.Tokens)
	}
	for quorumDID, tokens := range notice.MissingQuorumTokens {
		if quorumDID == "" || len(tokens) == 0 {
			return fmt.Errorf("notice lists an empty missing-quorum set")
		}
		want[quorumDID] = len(tokens)
	}
	if len(want) == 0 {
		return fmt.Errorf("notice lists no tokens")
	}
	collect := collectRecoveryCommitments
	if notice.CommitterType == constants.RecoveryCommitterType_Fullnode {
		collect = collectUnpledgedCommitments
	}
	for synced := false; ; synced = true {
		chain, err := c.recoveryChain(session.EphemeralNFTID)
		if err != nil {
			return fmt.Errorf("failed to read the ephemeral NFT chain: %w", err)
		}
		published := make(map[string]int)
		record := func(key string, cm types.RecoveryCommitment) {
			if _, seen := published[key]; !seen && cm.CommitterDID == notice.CommitterDID && cm.RequestID == notice.RequestID {
				published[key] = cm.TokenCount
			}
		}
		for _, cm := range collect(chain, session.UserDID) {
			if cm.CommitterType == notice.CommitterType {
				record("", cm)
			}
		}
		for _, cm := range collectMissingQuorumCommitments(chain, session.UserDID) {
			record(cm.QuorumDID, cm)
		}
		notFound, found := "", true
		for key, n := range want {
			got, ok := published[key]
			if !ok {
				notFound, found = key, false
				continue
			}
			if got != n {
				return fmt.Errorf("notice lists %d tokens, the commitment %d (missing quorum %q)", n, got, key)
			}
		}
		if found {
			return nil
		}
		if synced {
			if notFound == "" {
				return fmt.Errorf("%s %s published no commitment for this request", notice.CommitterType, notice.CommitterDID)
			}
			return fmt.Errorf("%s %s published no commitment for missing quorum %s", notice.CommitterType, notice.CommitterDID, notFound)
		}
		if err := c.SyncTransactionChainsFromPeer(committerAddr, []string{session.EphemeralNFTID}, nil, nil, false, false); err != nil {
			return fmt.Errorf("%s %s commitment not found and the ephemeral NFT sync failed: %w", notice.CommitterType, notice.CommitterDID, err)
		}
	}
}

// fetchTransactionChains pulls tokenIDs' chains from peerAddr with chainsAPI,
// sync_transaction_chain or recovery_fullnode_chains. Unlike
// SyncTransactionChainsFromPeer it does not apply them to the wallet.
func (c *Core) fetchTransactionChains(peerAddr, chainsAPI string, tokenIDs []string) (map[string][]types.TransactionWithRole, error) {
	p, err := c.getPeer(peerAddr)
	if err != nil {
		return nil, fmt.Errorf("peer %s is not reachable: %w", peerAddr, err)
	}
	defer p.Close()
	req := syncTxChainRequest{DID: peerAddr, TokenIDs: tokenIDs}
	var resp syncTxChainResponse
	if err := p.SendJSONRequest("POST", chainsAPI, nil, &req, &resp, false, 2*time.Minute); err != nil {
		return nil, fmt.Errorf("chain sync from %s failed: %w", peerAddr, err)
	}
	if !resp.Status {
		return nil, fmt.Errorf("chain sync from %s failed: %s", peerAddr, resp.Message)
	}
	return resp.Data, nil
}

// RecoveryFullnodeChains handles POST /rubix/v1/internal/recovery_fullnode_chains
// on a fullnode. It takes and returns the same bodies as
// sync_transaction_chain, but reads the chains the fullnode keeps for other
// DIDs, so the user can pull the chains of the fullnode's unpledged
// commitment.
func (c *Core) RecoveryFullnodeChains(request *ensweb.Request) *ensweb.Result {
	var req syncTxChainRequest
	if err := c.l.ParseJSON(request, &req); err != nil {
		return c.l.RenderJSON(request, &syncTxChainResponse{Message: "failed to parse request"}, http.StatusOK)
	}
	if !c.fullNode {
		return c.l.RenderJSON(request, &syncTxChainResponse{Message: "this node is not a fullnode"}, http.StatusOK)
	}
	chains, err := c.w.GetFullNodeTransactionChains(req.TokenIDs)
	if err != nil {
		c.log.Error("RecoveryFullnodeChains: failed to read chains", "err", err)
		return c.l.RenderJSON(request, &syncTxChainResponse{Message: "failed to read chains"}, http.StatusOK)
	}
	return c.l.RenderJSON(request, &syncTxChainResponse{Status: true, Message: "ok", Data: chains}, http.StatusOK)
}
