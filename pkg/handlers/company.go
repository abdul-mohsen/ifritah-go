package handlers

import (
	"database/sql"
	"errors"
	"ifritah/web-service-gin/pkg/audit"
	db "ifritah/web-service-gin/pkg/db/gen"
	"log"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
)

type CompanyResponse struct {
	Id   int    `json:"id"`
	Name string `json:"name"`
}

type companyDetailResponse struct {
	db.GetCompanyByIDRow
	UpdatedByName string `json:"updated_by_name,omitempty"`
}

func (h *handler) GetAllCompanies(c *gin.Context) {

	rows, err := h.DB.Query("SELECT id, name  FROM company ")

	if err != nil {
		return
	}
	var companyResponses []CompanyResponse
	for rows.Next() {
		var companyResponse CompanyResponse

		if err := rows.Scan(&companyResponse.Id, &companyResponse.Name); err != nil {
			return
		}

		companyResponses = append(companyResponses, companyResponse)
	}
	defer rows.Close()
	c.IndentedJSON(http.StatusOK, companyResponses)
}

func (h *handler) getUserCompany(c *gin.Context) int {
	// Get company_id from authenticated user's profile (NOT from request body)
	session := GetSessionInfo(c)
	var companyID int
	err := h.DB.QueryRow("SELECT COALESCE(company_id,1) FROM user WHERE id = ?", session.id).Scan(&companyID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to resolve company"})
		log.Printf("ERROR CreateBranch: could not get user company: %v", err)
		return 0
	}
	return companyID

}

func (h *handler) GetCompany(c *gin.Context) {
	cid := h.getUserCompany(c)
	if cid == 0 {
		return
	}
	row, err := h.queries.GetCompanyByID(c.Request.Context(), int32(cid))
	if err != nil {
		log.Printf("GetCompany: %v", err)
		c.JSON(404, gin.H{"detail": "company not found"})
		return
	}
	_, updatedByName := h.resolveActorNames(c.Request.Context(), nil, row.UpdatedBy)
	c.JSON(200, companyDetailResponse{
		GetCompanyByIDRow: row,
		UpdatedByName:     updatedByName,
	})
}

func (h *handler) UpdateCompany(c *gin.Context) {
	cid := h.getUserCompany(c)
	if cid == 0 {
		return
	}
	var req struct {
		Name   string `json:"name"`
		NameAr string `json:"name_ar" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		log.Printf("UpdateCompany: %v", err)
		c.JSON(400, gin.H{"detail": "name_ar is required"})
		return
	}

	ctx := handlerAuditContext(c)
	c.Request = c.Request.WithContext(ctx)

	tx, err := h.DB.BeginTx(ctx, nil)
	if err != nil {
		log.Printf("UpdateCompany begin tx: %v", err)
		c.JSON(500, gin.H{"detail": "update failed"})
		return
	}
	defer tx.Rollback()
	qtx := h.queries.WithTx(tx)

	var oldValues map[string]any
	if prev, prevErr := qtx.GetCompanyByID(ctx, int32(cid)); prevErr == nil {
		oldValues = map[string]any{
			"name":    prev.Name,
			"name_ar": prev.NameAr,
		}
	} else if !errors.Is(prevErr, sql.ErrNoRows) {
		log.Printf("UpdateCompany read previous company: %s", sanitizeForLog(prevErr.Error()))
	}

	res, err := qtx.UpdateCompany(ctx, db.UpdateCompanyParams{
		Name:      req.Name,
		NameAr:    &req.NameAr,
		UpdatedBy: actorUserIDPtr(ctx),
		ID:        int32(cid),
	})
	if err != nil {
		c.JSON(500, gin.H{"detail": "update failed"})
		return
	}
	affected, err := res.RowsAffected()
	if err != nil {
		c.JSON(500, gin.H{"detail": "update failed"})
		return
	}
	if affected > 0 {
		if err := audit.Record(ctx, tx, audit.Entry{
			EntityType: "company",
			EntityID:   strconv.Itoa(cid),
			Action:     "update",
			OldValues:  oldValues,
			NewValues: map[string]any{
				"name":    req.Name,
				"name_ar": req.NameAr,
			},
		}); err != nil {
			log.Printf("UpdateCompany audit: %s", sanitizeForLog(err.Error()))
			c.JSON(500, gin.H{"detail": "update failed"})
			return
		}
	}

	if err := tx.Commit(); err != nil {
		log.Printf("UpdateCompany commit: %s", sanitizeForLog(err.Error()))
		c.JSON(500, gin.H{"detail": "update failed"})
		return
	}

	c.JSON(200, gin.H{"detail": "success"})
}
