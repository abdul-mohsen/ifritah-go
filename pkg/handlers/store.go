package handlers

import (
	"context"
	"database/sql"
	"ifritah/web-service-gin/pkg/audit"
	"ifritah/web-service-gin/pkg/pagination"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
)

type Store struct {
	Id        int     `json:"id"`
	AddressId *int    `json:"address_id"`
	Name      *string `json:"name"`
}

func (h *handler) getStores(user userSession) []Store {
	stores, err := h.getStoresWithError(context.Background(), user)
	if err != nil {
		log.Printf("getStores: %v", err)
		return nil
	}
	return stores
}

func (h *handler) getStoresWithError(ctx context.Context, user userSession) ([]Store, error) {
	rows, err := h.listStoresForScope(ctx, user.id, "")
	if err != nil {
		return nil, err
	}
	return storesFromScopeRows(rows), nil
}

func (h *handler) getStoreIds(c *gin.Context) []int32 {

	userSession := GetSessionInfo(c)
	if role := authenticatedRole(c); role != "" {
		ids, err := h.loadStoreIDs(c.Request.Context(), userSession.id, role)
		if err != nil {
			log.Printf("getStoreIds scoped query: %v", err)
			return nil
		}
		return ids
	}

	rows, err := h.DB.Query(`select store.id from store join company on store.company_id = company.id join user on user.id= ? and company.id=user.company_id`, userSession.id)

	if err != nil {
		log.Printf("getStoreIds query: %v", err)
		return nil
	}

	var ids []int32

	for rows.Next() {
		var id int32
		if err := rows.Scan(&id); err != nil {
			log.Printf("getStoreIds scan: %v", err)
			return nil
		}
		ids = append(ids, id)
	}

	return ids
}

// GetStores returns the calling user's accessible stores wrapped in
// the standard cursor-pagination envelope. Stores per company are
// bounded (typically <10), so we return the full set in one page —
// no real seek; HasMore is always false. Keeping the envelope shape
// keeps the wire contract uniform across all list endpoints.
//
// Search (FE §1): a free-text `query` is matched case-insensitively
// against `name`. Filter is applied in-memory because the row count
// is bounded and pushing it to SQL would mean teaching the legacy
// `getStores` query about a new arg path.
// storesListRequest is the wire shape for GetStores. POST clients
// send it as a JSON body; GET clients send the same fields via the
// query string and we overlay them in applyStoresQueryStringOverlay.
type storesListRequest struct {
	Query *string `json:"query"`
	Sort  string  `json:"sort"`
	Dir   string  `json:"dir"`
}

// applyStoresQueryStringOverlay copies non-empty `?query=&sort=&dir=`
// query-string params on top of the JSON body so GET and POST share
// one code path. Query-string wins when both are present.
func applyStoresQueryStringOverlay(c *gin.Context, req *storesListRequest) {
	if q := c.Query("query"); q != "" {
		v := q
		req.Query = &v
	}
	if s := c.Query("sort"); s != "" {
		req.Sort = s
	}
	if d := c.Query("dir"); d != "" {
		req.Dir = d
	}
}

// filterStoresByQuery does a case-insensitive substring match on
// Store.Name. Bounded slice → in-memory is the right tool here.
func filterStoresByQuery(stores []Store, query *string) []Store {
	if query == nil || *query == "" {
		return stores
	}
	needle := strings.ToLower(*query)
	out := make([]Store, 0, len(stores))
	for _, s := range stores {
		name := ""
		if s.Name != nil {
			name = strings.ToLower(*s.Name)
		}
		if strings.Contains(name, needle) {
			out = append(out, s)
		}
	}
	return out
}

// storeSortCmp removed: sort over the current page is now FE-driven.

func (h *handler) GetStores(c *gin.Context) {
	var req storesListRequest
	// Best-effort JSON bind (POST clients). GET callers send no body.
	_ = c.ShouldBindJSON(&req)
	applyStoresQueryStringOverlay(c, &req)

	stores, err := h.getStoresForRequest(c)
	if err != nil {
		log.Printf("GetStores: %v", err)
		c.AbortWithError(http.StatusInternalServerError, err)
		return
	}
	stores = filterStoresByQuery(stores, req.Query)

	c.JSON(http.StatusOK, pagination.Envelope[Store]{Items: stores})
}

func (h *handler) getStoresForRequest(c *gin.Context) ([]Store, error) {
	role := authenticatedRole(c)
	if role == "" {
		return h.getStoresWithError(c.Request.Context(), GetSessionInfo(c))
	}

	userID := userIDFromContext(c)
	rows, err := h.listStoresForScope(c.Request.Context(), userID, role)
	if err != nil {
		return nil, err
	}
	return storesFromScopeRows(rows), nil
}

// ── GET /api/v2/store/:id ───────────────────────────────────────────────────
// Returns a single store with branch info and national address fields.

func (h *handler) GetStore(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		log.Printf("GetStore: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{"detail": "invalid store ID"})
		return
	}

	var s struct {
		ID             int    `json:"id"`
		Name           string `json:"name"`
		Status         string `json:"status"`
		CompanyID      *int   `json:"company_id"`
		BranchID       *int   `json:"branch_id"`
		BranchName     string `json:"branch_name"`
		AddressName    string `json:"address_name"`
		BuildingNumber string `json:"building_number"`
		StreetName     string `json:"street_name"`
		District       string `json:"district"`
		City           string `json:"city"`
		Region         string `json:"region"`
		PostalCode     string `json:"postal_code"`
		AdditionalNum  string `json:"additional_number"`
		UnitNumber     string `json:"unit_number"`
		Country        string `json:"country"`
		CreatedBy      *int32 `json:"created_by"`
		UpdatedBy      *int32 `json:"updated_by"`
		CreatedByName  string `json:"created_by_name,omitempty"`
		UpdatedByName  string `json:"updated_by_name,omitempty"`
		CreatedAt      string `json:"created_at"`
		UpdatedAt      string `json:"updated_at"`
	}

	err = h.DB.QueryRow(`
		SELECT s.id, s.name, COALESCE(s.status,''), s.company_id,
		       s.branch_id, COALESCE(b.name,'') AS branch_name,
		       COALESCE(s.address_name,''),
		       COALESCE(s.building_number,''), COALESCE(s.street_name,''),
		       COALESCE(s.district,''), COALESCE(s.city,''),
		       COALESCE(s.region,''), COALESCE(s.postal_code,''),
		       COALESCE(s.additional_number,''), COALESCE(s.unit_number,''),
		       COALESCE(s.country,'SA'),
		       s.created_by, s.updated_by,
		       s.created_at, s.updated_at
		FROM store s
		LEFT JOIN branches b ON b.id = s.branch_id
		WHERE s.id = ?
	`, id).Scan(&s.ID, &s.Name, &s.Status, &s.CompanyID,
		&s.BranchID, &s.BranchName, &s.AddressName,
		&s.BuildingNumber, &s.StreetName, &s.District, &s.City,
		&s.Region, &s.PostalCode, &s.AdditionalNum, &s.UnitNumber,
		&s.Country, &s.CreatedBy, &s.UpdatedBy, &s.CreatedAt, &s.UpdatedAt)
	if err != nil {
		log.Printf("GetStore: %v", err)
		c.JSON(http.StatusNotFound, gin.H{"detail": "store not found"})
		return
	}

	s.CreatedByName, s.UpdatedByName = h.resolveActorNames(c.Request.Context(), s.CreatedBy, s.UpdatedBy)
	c.JSON(http.StatusOK, gin.H{"detail": s})
}

// ── POST /api/v2/store ──────────────────────────────────────────────────────
// Creates a new store, optionally linked to a branch.

func (h *handler) CreateStore(c *gin.Context) {
	var req struct {
		Name           string `json:"name" binding:"required"`
		BranchID       *int   `json:"branch_id"`
		AddressName    string `json:"address_name"`
		BuildingNumber string `json:"building_number"`
		StreetName     string `json:"street_name"`
		District       string `json:"district"`
		City           string `json:"city"`
		Region         string `json:"region"`
		PostalCode     string `json:"postal_code"`
		AdditionalNum  string `json:"additional_number"`
		UnitNumber     string `json:"unit_number"`
		Country        string `json:"country"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		log.Printf("CreateStore: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{"detail": "الاسم مطلوب"})
		return
	}

	// Validate branch_id if provided
	if req.BranchID != nil {
		var exists int
		h.DB.QueryRow("SELECT COUNT(*) FROM branches WHERE id = ?", *req.BranchID).Scan(&exists)
		if exists == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"detail": "الفرع غير موجود"})
			return
		}
	}

	// Get company_id from authenticated user's session (set in JWT claims)
	companyID := h.getUserCompany(c)

	country := req.Country
	if country == "" {
		country = "SA"
	}

	ctx := handlerAuditContext(c)
	c.Request = c.Request.WithContext(ctx)
	actor := actorNullInt32(ctx)

	tx, err := h.DB.BeginTx(ctx, nil)
	if err != nil {
		log.Printf("ERROR CreateStore begin tx: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to create store"})
		return
	}
	defer tx.Rollback()

	result, err := tx.ExecContext(ctx, `
		INSERT INTO store (name, company_id, branch_id, address_name,
		       building_number, street_name, district, city, region,
		       postal_code, additional_number, unit_number, country,
		       created_by, updated_by)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, req.Name, companyID, req.BranchID, req.AddressName,
		req.BuildingNumber, req.StreetName, req.District, req.City,
		req.Region, req.PostalCode, req.AdditionalNum, req.UnitNumber, country,
		actor, actor)
	if err != nil {
		log.Printf("ERROR CreateStore: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to create store"})
		return
	}

	id, _ := result.LastInsertId()
	var branchIDPtr *uint64
	if req.BranchID != nil && *req.BranchID > 0 {
		bid := uint64(*req.BranchID)
		branchIDPtr = &bid
	}
	var storeIDPtr *uint64
	if id > 0 {
		sid := uint64(id)
		storeIDPtr = &sid
	}
	if err := audit.Record(ctx, tx, audit.Entry{
		BranchID:   branchIDPtr,
		StoreID:    storeIDPtr,
		EntityType: "store",
		EntityID:   strconv.FormatInt(id, 10),
		Action:     "create",
		NewValues: map[string]any{
			"name":              req.Name,
			"company_id":        companyID,
			"branch_id":         req.BranchID,
			"address_name":      req.AddressName,
			"building_number":   req.BuildingNumber,
			"street_name":       req.StreetName,
			"district":          req.District,
			"city":              req.City,
			"region":            req.Region,
			"postal_code":       req.PostalCode,
			"additional_number": req.AdditionalNum,
			"unit_number":       req.UnitNumber,
			"country":           country,
		},
	}); err != nil {
		log.Printf("ERROR CreateStore audit: %s", sanitizeForLog(err.Error()))
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to create store"})
		return
	}

	if err := tx.Commit(); err != nil {
		log.Printf("ERROR CreateStore commit: %s", sanitizeForLog(err.Error()))
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to create store"})
		return
	}

	c.JSON(http.StatusCreated, gin.H{
		"detail": gin.H{
			"id":   id,
			"name": req.Name,
		},
	})
}

// ── PUT /api/v2/store/:id ───────────────────────────────────────────────────
// Updates an existing store.

func (h *handler) UpdateStore(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		log.Printf("UpdateStore: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{"detail": "invalid store ID"})
		return
	}

	var req struct {
		Name           string `json:"name" binding:"required"`
		BranchID       *int   `json:"branch_id"`
		AddressName    string `json:"address_name"`
		BuildingNumber string `json:"building_number"`
		StreetName     string `json:"street_name"`
		District       string `json:"district"`
		City           string `json:"city"`
		Region         string `json:"region"`
		PostalCode     string `json:"postal_code"`
		AdditionalNum  string `json:"additional_number"`
		UnitNumber     string `json:"unit_number"`
		Country        string `json:"country"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		log.Printf("UpdateStore: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{"detail": "invalid request"})
		return
	}

	// Get company_id from authenticated user's session (set in JWT claims)
	companyID := h.getUserCompany(c)

	// Validate branch_id if provided
	if req.BranchID != nil {
		var exists int
		h.DB.QueryRow("SELECT COUNT(*) FROM branches WHERE id = ?", *req.BranchID).Scan(&exists)
		if exists == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"detail": "الفرع غير موجود"})
			return
		}
	}

	country := req.Country
	if country == "" {
		country = "SA"
	}

	ctx := handlerAuditContext(c)
	c.Request = c.Request.WithContext(ctx)

	tx, err := h.DB.BeginTx(ctx, nil)
	if err != nil {
		log.Printf("ERROR UpdateStore begin tx: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to update store"})
		return
	}
	defer tx.Rollback()

	var oldValues map[string]any
	var (
		oldName, oldAddressName, oldBuilding, oldStreet, oldDistrict string
		oldCity, oldRegion, oldPostal, oldAdditional, oldUnit        string
		oldCountry                                                   string
		oldCompanyID                                                 *int
		oldBranchID                                                  *int
	)
	if scanErr := tx.QueryRowContext(ctx, `
		SELECT name, company_id, branch_id, COALESCE(address_name,''),
		       COALESCE(building_number,''), COALESCE(street_name,''),
		       COALESCE(district,''), COALESCE(city,''), COALESCE(region,''),
		       COALESCE(postal_code,''), COALESCE(additional_number,''),
		       COALESCE(unit_number,''), COALESCE(country,'SA')
		FROM store WHERE id = ?
	`, id).Scan(
		&oldName, &oldCompanyID, &oldBranchID, &oldAddressName,
		&oldBuilding, &oldStreet, &oldDistrict, &oldCity, &oldRegion,
		&oldPostal, &oldAdditional, &oldUnit, &oldCountry,
	); scanErr == nil {
		oldValues = map[string]any{
			"name":              oldName,
			"company_id":        oldCompanyID,
			"branch_id":         oldBranchID,
			"address_name":      oldAddressName,
			"building_number":   oldBuilding,
			"street_name":       oldStreet,
			"district":          oldDistrict,
			"city":              oldCity,
			"region":            oldRegion,
			"postal_code":       oldPostal,
			"additional_number": oldAdditional,
			"unit_number":       oldUnit,
			"country":           oldCountry,
		}
	} else if scanErr != sql.ErrNoRows {
		log.Printf("UpdateStore read previous store: %v", scanErr)
	}

	res, err := tx.ExecContext(ctx, `
		UPDATE store SET name=?, company_id=?, branch_id=?, address_name=?,
		       building_number=?, street_name=?, district=?, city=?, region=?,
		       postal_code=?, additional_number=?, unit_number=?, country=?,
		       updated_by=?
		WHERE id=?
	`, req.Name, companyID, req.BranchID, req.AddressName,
		req.BuildingNumber, req.StreetName, req.District, req.City,
		req.Region, req.PostalCode, req.AdditionalNum, req.UnitNumber,
		country, actorNullInt32(ctx), id)
	if err != nil {
		log.Printf("ERROR UpdateStore: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to update store"})
		return
	}
	affected, err := res.RowsAffected()
	if err != nil {
		log.Printf("ERROR UpdateStore rows affected: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to update store"})
		return
	}
	if affected > 0 {
		var branchIDPtr *uint64
		if req.BranchID != nil && *req.BranchID > 0 {
			bid := uint64(*req.BranchID)
			branchIDPtr = &bid
		}
		var storeIDPtr *uint64
		if id > 0 {
			sid := uint64(id)
			storeIDPtr = &sid
		}
		if err := audit.Record(ctx, tx, audit.Entry{
			BranchID:   branchIDPtr,
			StoreID:    storeIDPtr,
			EntityType: "store",
			EntityID:   strconv.Itoa(id),
			Action:     "update",
			OldValues:  oldValues,
			NewValues: map[string]any{
				"name":              req.Name,
				"company_id":        companyID,
				"branch_id":         req.BranchID,
				"address_name":      req.AddressName,
				"building_number":   req.BuildingNumber,
				"street_name":       req.StreetName,
				"district":          req.District,
				"city":              req.City,
				"region":            req.Region,
				"postal_code":       req.PostalCode,
				"additional_number": req.AdditionalNum,
				"unit_number":       req.UnitNumber,
				"country":           country,
			},
		}); err != nil {
			log.Printf("ERROR UpdateStore audit: %s", sanitizeForLog(err.Error()))
			c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to update store"})
			return
		}
	}

	if err := tx.Commit(); err != nil {
		log.Printf("ERROR UpdateStore commit: %s", sanitizeForLog(err.Error()))
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to update store"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"detail": "success"})
}

// ── DELETE /api/v2/store/:id ────────────────────────────────────────────────
// Deletes a store. Prevents deletion if it has linked bills or products.

func (h *handler) DeleteStore(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		log.Printf("DeleteStore: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{"detail": "invalid store ID"})
		return
	}

	// Check for referenced bills
	var billCount int
	h.DB.QueryRow("SELECT COUNT(*) FROM bill WHERE store_id = ?", id).Scan(&billCount)
	if billCount > 0 {
		c.JSON(http.StatusConflict, gin.H{
			"detail": "لا يمكن حذف المستودع — يوجد فواتير مرتبطة به",
		})
		return
	}

	// Check for referenced products
	var prodCount int
	h.DB.QueryRow("SELECT COUNT(*) FROM product WHERE store_id = ? AND is_deleted = 0", id).Scan(&prodCount)
	if prodCount > 0 {
		c.JSON(http.StatusConflict, gin.H{
			"detail": "لا يمكن حذف المستودع — يوجد منتجات مرتبطة به",
		})
		return
	}

	ctx := handlerAuditContext(c)
	c.Request = c.Request.WithContext(ctx)

	tx, err := h.DB.BeginTx(ctx, nil)
	if err != nil {
		log.Printf("ERROR DeleteStore begin tx: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to delete store"})
		return
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx, "DELETE FROM store WHERE id = ?", id)
	if err != nil {
		log.Printf("ERROR DeleteStore: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to delete store"})
		return
	}

	affected, err := res.RowsAffected()
	if err != nil {
		log.Printf("ERROR DeleteStore rows affected: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to delete store"})
		return
	}
	if affected == 0 {
		c.JSON(http.StatusNotFound, gin.H{"detail": "store not found"})
		return
	}

	var storeIDPtr *uint64
	if id > 0 {
		sid := uint64(id)
		storeIDPtr = &sid
	}
	if err := audit.Record(ctx, tx, audit.Entry{
		StoreID:    storeIDPtr,
		EntityType: "store",
		EntityID:   strconv.Itoa(id),
		Action:     "delete",
	}); err != nil {
		log.Printf("ERROR DeleteStore audit: %s", sanitizeForLog(err.Error()))
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to delete store"})
		return
	}

	if err := tx.Commit(); err != nil {
		log.Printf("ERROR DeleteStore commit: %s", sanitizeForLog(err.Error()))
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to delete store"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"detail": "success"})
}
