package api

import (
	"net/http"
	"strconv"
	"time"

	nofxstore "nofx/store"

	"github.com/gin-gonic/gin"
)

// handleListProposals returns AI-suggested strategy changes awaiting review.
func (s *Server) handleListProposals(c *gin.Context) {
	userID := c.GetString("user_id")
	if userID == "" {
		SafeBadRequest(c, "Missing user")
		return
	}

	limit, _ := strconv.Atoi(c.Query("limit"))
	proposals, err := s.store.StrategyProposal().List(userID, c.Query("trader_id"), c.Query("status"), limit)
	if err != nil {
		SafeInternalError(c, "List proposals", err)
		return
	}
	if proposals == nil {
		proposals = []nofxstore.StrategyProposal{}
	}
	c.JSON(http.StatusOK, gin.H{"proposals": proposals})
}

// handleApproveProposal applies a proposed parameter change.
//
// Ordering matters here. The live value is compared against the snapshot taken
// when the proposal was made BEFORE anything is written: if the strategy changed
// in between, the reviewer is looking at a diff that no longer describes
// reality, and applying would silently revert whatever changed.
func (s *Server) handleApproveProposal(c *gin.Context) {
	userID := c.GetString("user_id")
	if userID == "" {
		SafeBadRequest(c, "Missing user")
		return
	}

	proposalID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		SafeBadRequest(c, "Invalid proposal ID")
		return
	}

	proposals := s.store.StrategyProposal()
	proposal, err := proposals.Get(userID, proposalID)
	if err != nil {
		SafeInternalError(c, "Get proposal", err)
		return
	}
	if proposal == nil {
		SafeNotFound(c, "Proposal")
		return
	}
	if proposal.Status != nofxstore.ProposalPending {
		c.JSON(http.StatusConflict, gin.H{"error": "Proposal is no longer pending"})
		return
	}
	if proposal.ExpiresAt > 0 && proposal.ExpiresAt < time.Now().UTC().UnixMilli() {
		_ = proposals.Settle(proposal.ID, nofxstore.ProposalExpired, userID, "expired before review", "", "")
		c.JSON(http.StatusConflict, gin.H{"error": "Proposal has expired"})
		return
	}

	strategy, err := s.store.Strategy().Get(userID, proposal.StrategyID)
	if err != nil || strategy == nil {
		SafeNotFound(c, "Strategy")
		return
	}
	configBefore := strategy.Config

	cfg, err := strategy.ParseConfig()
	if err != nil {
		SafeInternalError(c, "Parse strategy config", err)
		return
	}

	if err := nofxstore.ApplyProposal(cfg, proposal); err != nil {
		// A stale snapshot is the expected failure here, not a server fault.
		_ = proposals.Settle(proposal.ID, nofxstore.ProposalSuperseded, userID, err.Error(), "", "")
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}

	if err := strategy.SetConfig(cfg); err != nil {
		SafeInternalError(c, "Serialize strategy config", err)
		return
	}
	if err := s.store.Strategy().Update(strategy); err != nil {
		_ = proposals.Settle(proposal.ID, nofxstore.ProposalApplyFailed, userID, err.Error(), "", "")
		SafeInternalError(c, "Update strategy", err)
		return
	}

	if err := proposals.Settle(proposal.ID, nofxstore.ProposalApproved, userID,
		c.Query("note"), configBefore, strategy.Config); err != nil {
		SafeInternalError(c, "Settle proposal", err)
		return
	}

	// Running traders pick this up on their next cycle: reloadStrategyConfigIfChanged
	// compares the stored config string, so no extra notification path is needed.
	c.JSON(http.StatusOK, gin.H{
		"ok":      true,
		"param":   proposal.Param,
		"applied": proposal.ProposedValue,
	})
}

// handleRejectProposal declines a proposed change.
func (s *Server) handleRejectProposal(c *gin.Context) {
	userID := c.GetString("user_id")
	if userID == "" {
		SafeBadRequest(c, "Missing user")
		return
	}

	proposalID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		SafeBadRequest(c, "Invalid proposal ID")
		return
	}

	proposal, err := s.store.StrategyProposal().Get(userID, proposalID)
	if err != nil {
		SafeInternalError(c, "Get proposal", err)
		return
	}
	if proposal == nil {
		SafeNotFound(c, "Proposal")
		return
	}

	var req struct {
		Note string `json:"note"`
	}
	_ = c.ShouldBindJSON(&req)

	if err := s.store.StrategyProposal().Settle(proposal.ID, nofxstore.ProposalRejected, userID, req.Note, "", ""); err != nil {
		SafeInternalError(c, "Reject proposal", err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}
