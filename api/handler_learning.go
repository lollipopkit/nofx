package api

import (
	"net/http"
	"strconv"

	nofxstore "nofx/store"

	"github.com/gin-gonic/gin"
)

// handleListLessons returns the lessons this trader has distilled from its own
// closed trades.
func (s *Server) handleListLessons(c *gin.Context) {
	_, traderID, err := s.getTraderFromQuery(c)
	if err != nil {
		SafeBadRequest(c, "Invalid trader ID")
		return
	}

	trader, err := s.traderManager.GetTrader(traderID)
	if err != nil {
		SafeNotFound(c, "Trader")
		return
	}
	store := trader.GetStore()
	if store == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Store not available"})
		return
	}

	limit, _ := strconv.Atoi(c.Query("limit"))
	lessons, err := store.Lesson().List(trader.GetID(), c.Query("status"), limit)
	if err != nil {
		SafeInternalError(c, "List lessons", err)
		return
	}
	if lessons == nil {
		lessons = []nofxstore.TraderLesson{}
	}
	c.JSON(http.StatusOK, gin.H{"lessons": lessons})
}

// handleUpdateLesson promotes, archives or reactivates a lesson.
//
// This is the manual override for a mechanism that is otherwise fully
// automatic: it lets a lesson be put into circulation before it has accumulated
// enough evidence, or pulled out when it is plainly wrong.
func (s *Server) handleUpdateLesson(c *gin.Context) {
	_, traderID, err := s.getTraderFromQuery(c)
	if err != nil {
		SafeBadRequest(c, "Invalid trader ID")
		return
	}

	trader, err := s.traderManager.GetTrader(traderID)
	if err != nil {
		SafeNotFound(c, "Trader")
		return
	}
	store := trader.GetStore()
	if store == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Store not available"})
		return
	}

	lessonID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		SafeBadRequest(c, "Invalid lesson ID")
		return
	}

	var req struct {
		Status string `json:"status"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		SafeBadRequest(c, "Invalid request body")
		return
	}
	switch req.Status {
	case nofxstore.LessonActive, nofxstore.LessonShadow, nofxstore.LessonArchived:
	default:
		SafeBadRequest(c, "status must be one of: active, shadow, archived")
		return
	}

	if err := store.Lesson().SetStatus(trader.GetID(), lessonID, req.Status); err != nil {
		SafeInternalError(c, "Update lesson", err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "status": req.Status})
}

// handleListReflections returns the per-trade reflection ledger, including the
// attempts that failed — a run of parse_failed rows is the signal that the
// reflection prompt or the model is misbehaving.
func (s *Server) handleListReflections(c *gin.Context) {
	_, traderID, err := s.getTraderFromQuery(c)
	if err != nil {
		SafeBadRequest(c, "Invalid trader ID")
		return
	}

	trader, err := s.traderManager.GetTrader(traderID)
	if err != nil {
		SafeNotFound(c, "Trader")
		return
	}
	store := trader.GetStore()
	if store == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Store not available"})
		return
	}

	limit, _ := strconv.Atoi(c.Query("limit"))
	reflections, err := store.Lesson().ListReflections(trader.GetID(), limit)
	if err != nil {
		SafeInternalError(c, "List reflections", err)
		return
	}
	if reflections == nil {
		reflections = []nofxstore.TradeReflection{}
	}
	c.JSON(http.StatusOK, gin.H{"reflections": reflections})
}
