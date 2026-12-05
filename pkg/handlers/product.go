package handlers

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"ifritah/web-service-gin/pkg/audit"
	db "ifritah/web-service-gin/pkg/db/gen"
	"ifritah/web-service-gin/pkg/model"
	"ifritah/web-service-gin/pkg/pagination"

	"github.com/gin-gonic/gin"
	"github.com/go-sql-driver/mysql"
	"github.com/shopspring/decimal"
)

type productDetailResponse struct {
	db.Product
	CreatedByName string `json:"created_by_name,omitempty"`
	UpdatedByName string `json:"updated_by_name,omitempty"`
}

type AddQuantityRequest struct {
	StoreId  int32        `json:"store_id" binding:"required"`
	Products []AddProduct `json:"products" binding:"required,dive"`
}

type UpdateProductRequest struct {
	Quantity    decimal.Decimal `json:"quantity" binding:"required"`
	Price       decimal.Decimal `json:"price" binding:"required"`
	CostPrice   decimal.Decimal `json:"cost_price" binding:"required"`
	ShelfNumber string          `json:"shelf_number"`
}
type AddProduct struct {
	Id          int32           `json:"product_id"`
	Name        string          `json:"name"`
	Quantity    decimal.Decimal `json:"quantity" binding:"required"`
	Price       decimal.Decimal `json:"price" binding:"required"`
	CostPrice   decimal.Decimal `json:"cost_price" binding:"required"`
	ShelfNumber string          `json:"shelf_number"`
}

func (h *handler) AddQuantity(c *gin.Context) {

	var request AddQuantityRequest
	if err := c.BindJSON(&request); err != nil {
		c.AbortWithError(http.StatusBadRequest, err)
		return
	}

	storeIds := h.getStoreIds(c)

	if len(request.Products) == 0 {
		c.AbortWithError(http.StatusBadRequest, fmt.Errorf("ERR: missing required value"))
		return
	}

	if !slices.Contains(storeIds, request.StoreId) {
		c.AbortWithError(http.StatusBadRequest, fmt.Errorf("ERR: store id does not match"))
		return
	}

	// Validate all items up front before starting a DB transaction.
	for _, value := range request.Products {
		if value.Id <= 0 && strings.TrimSpace(value.Name) == "" {
			c.AbortWithError(http.StatusBadRequest, fmt.Errorf("ERR: product id or name is required"))
			return
		}
	}

	ctx := handlerAuditContext(c)
	c.Request = c.Request.WithContext(ctx)
	actor := actorUserIDPtr(ctx)

	tx, err := h.DB.BeginTx(ctx, nil)
	if err != nil {
		c.AbortWithError(http.StatusInternalServerError, err)
		return
	}
	defer tx.Rollback()
	qtx := h.queries.WithTx(tx)

	for _, value := range request.Products {
		name := strings.TrimSpace(value.Name)

		var articleID *int32
		if value.Id > 0 {
			v := value.Id
			articleID = &v
		}
		var productName *string
		if name != "" {
			n := name
			productName = &n
		}

		args := db.AddProductParams{
			ArticleID:   articleID,
			Quantity:    value.Quantity,
			Price:       value.Price,
			CostPrice:   value.CostPrice,
			ShelfNumber: &value.ShelfNumber,
			StoreID:     request.StoreId,
			Name:        productName,
			CreatedBy:   actor,
			UpdatedBy:   actor,
		}
		res, err := qtx.AddProduct(ctx, args)
		if err != nil {
			var mysqlErr *mysql.MySQLError
			if errors.As(err, &mysqlErr) && mysqlErr.Number == 1062 {
				c.AbortWithError(http.StatusBadRequest, fmt.Errorf("Product already exists in this store"))
				return
			}
			c.AbortWithError(http.StatusInternalServerError, err)
			return
		}
		affected, _ := res.RowsAffected()
		if affected > 0 {
			lastID, _ := res.LastInsertId()
			entityID := strconv.FormatInt(lastID, 10)
			if lastID <= 0 {
				if value.Id > 0 {
					entityID = fmt.Sprintf("store:%d:article:%d", request.StoreId, value.Id)
				} else {
					entityID = fmt.Sprintf("store:%d", request.StoreId)
				}
			}
			newVals := map[string]any{
				"store_id":     request.StoreId,
				"quantity":     value.Quantity.StringFixed(3),
				"price":        value.Price.StringFixed(2),
				"cost_price":   value.CostPrice.StringFixed(2),
				"shelf_number": value.ShelfNumber,
			}
			if articleID != nil {
				newVals["article_id"] = *articleID
			}
			if productName != nil {
				newVals["name"] = *productName
			}
			if err := audit.Record(ctx, tx, audit.Entry{
				StoreID:    uint64FromInt32Ptr(request.StoreId),
				EntityType: "product",
				EntityID:   entityID,
				Action:     "add_quantity",
				NewValues:  newVals,
			}); err != nil {
				log.Printf("AddQuantity audit: %s", sanitizeForLog(err.Error()))
				c.AbortWithError(http.StatusInternalServerError, err)
				return
			}
		}
	}

	if err := tx.Commit(); err != nil {
		c.AbortWithError(http.StatusInternalServerError, err)
		return
	}

	c.Status(http.StatusOK)

}

func (h *handler) UpdateProduct(c *gin.Context) {

	Id, err := strconv.ParseInt(c.Param("id"), 10, 64)

	if err != nil {
		c.AbortWithError(http.StatusInternalServerError, err)
		return
	}

	id := uint64(Id)

	var request UpdateProductRequest
	if err := c.BindJSON(&request); err != nil {
		c.AbortWithError(http.StatusBadRequest, err)
		return
	}

	ctx := handlerAuditContext(c)
	c.Request = c.Request.WithContext(ctx)
	actor := actorUserIDPtr(ctx)

	tx, err := h.DB.BeginTx(ctx, nil)
	if err != nil {
		c.AbortWithError(http.StatusInternalServerError, err)
		return
	}
	defer tx.Rollback()
	qtx := h.queries.WithTx(tx)

	var (
		oldValues map[string]any
		storeID   *uint64
	)
	if prev, prevErr := qtx.GetProduct(ctx, id); prevErr == nil {
		shelf := ""
		if prev.ShelfNumber != nil {
			shelf = *prev.ShelfNumber
		}
		storeID = uint64FromInt32Ptr(prev.StoreID)
		oldValues = map[string]any{
			"quantity":     prev.Quantity.StringFixed(3),
			"price":        prev.Price.StringFixed(2),
			"cost_price":   prev.CostPrice.StringFixed(2),
			"shelf_number": shelf,
		}
	} else if !errors.Is(prevErr, sql.ErrNoRows) {
		log.Printf("UpdateProduct read previous product: %s", sanitizeForLog(prevErr.Error()))
	}

	args := db.UpdateProductParams{
		Quantity:    request.Quantity,
		Price:       request.Price,
		CostPrice:   request.CostPrice,
		ShelfNumber: &request.ShelfNumber,
		UpdatedBy:   actor,
		ID:          id,
	}
	res, err := qtx.UpdateProduct(ctx, args)
	if err != nil {
		c.AbortWithError(http.StatusBadRequest, err)
		return
	}
	affected, err := res.RowsAffected()
	if err != nil {
		c.AbortWithError(http.StatusInternalServerError, err)
		return
	}
	if affected > 0 {
		if err := audit.Record(ctx, tx, audit.Entry{
			StoreID:    storeID,
			EntityType: "product",
			EntityID:   strconv.FormatUint(id, 10),
			Action:     "update",
			OldValues:  oldValues,
			NewValues: map[string]any{
				"quantity":     request.Quantity.StringFixed(3),
				"price":        request.Price.StringFixed(2),
				"cost_price":   request.CostPrice.StringFixed(2),
				"shelf_number": request.ShelfNumber,
			},
		}); err != nil {
			log.Printf("UpdateProduct audit: %s", sanitizeForLog(err.Error()))
			c.AbortWithError(http.StatusInternalServerError, err)
			return
		}
	}

	if err := tx.Commit(); err != nil {
		c.AbortWithError(http.StatusInternalServerError, err)
		return
	}

	c.Status(http.StatusOK)

}

const productListSort = "-id"

// errGetAllProducts is the log-prefix format used by every error path
// in GetAllProducts (Sonar S1192).
const errGetAllProducts = "GetAllProducts: %v"

// applyProductStockFilter filters a page in memory.
//
//	"in"  → quantity > 0
//	"out" → quantity == 0
//	"low" → 0 < quantity <= min_stock
//	""    → no filter (returns input unchanged)
//	unknown → no-op
func applyProductStockFilter(products []db.Product, stock string) []db.Product {
	if stock == "" {
		return products
	}
	out := make([]db.Product, 0, len(products))
	for _, p := range products {
		if productMatchesStock(p, stock) {
			out = append(out, p)
		}
	}
	return out
}

func productMatchesStock(p db.Product, stock string) bool {
	switch stock {
	case "in":
		return p.Quantity.GreaterThan(decimal.Zero)
	case "out":
		return p.Quantity.IsZero()
	case "low":
		lowThr := decimal.NewFromInt(int64(p.MinStock))
		return p.Quantity.GreaterThan(decimal.Zero) && p.Quantity.LessThanOrEqual(lowThr)
	default:
		return true
	}
}

func (h *handler) GetAllProducts(c *gin.Context) {
	user := GetSessionInfo(c)

	request := model.PaginationRequest{}

	if err := c.BindJSON(&request); err != nil {
		log.Printf(errGetAllProducts, err)
		c.Status(http.StatusBadRequest)
		return
	}

	listReq := listRequestFromPagination(request)
	if err := listReq.Validate(productListSort); err != nil {
		log.Printf(errGetAllProducts, err)
		c.Status(http.StatusBadRequest)
		return
	}

	cur, _ := listReq.DecodedCursor()
	cursorID := cursorIDOnly(cur)
	limit := listReq.EffectiveLimit()

	queryLike, queryIDMatch := buildLikeAndDigitsExact(request.Query)
	partNumberPrefix := buildPlainPrefixFilter(request.PartNumber)
	barcodePrefix := buildPlainPrefixFilter(request.Barcode)

	args := db.GetAllProductParams{
		ID:               int32(user.id),
		QueryLike:        queryLike,
		QueryIDMatch:     queryIDMatch,
		PartNumberPrefix: partNumberPrefix,
		BarcodePrefix:    barcodePrefix,
		CursorID:         cursorID,
		Limit:            int32(limit + 1),
	}

	products, err := h.queries.GetAllProduct(c.Request.Context(), args)
	if err != nil {
		log.Printf(errGetAllProducts, err)
		c.AbortWithError(http.StatusInternalServerError, err)
		return
	}

	products = applyProductStockFilter(products, request.Stock)

	actorIDs := make([]int32, 0)
	for _, p := range products {
		if p.CreatedBy != nil && *p.CreatedBy > 0 {
			actorIDs = append(actorIDs, *p.CreatedBy)
		}
		if p.UpdatedBy != nil && *p.UpdatedBy > 0 {
			actorIDs = append(actorIDs, *p.UpdatedBy)
		}
	}
	actorNames := h.resolveActorNamesBatch(c.Request.Context(), actorIDs)
	enriched := make([]productDetailResponse, 0, len(products))
	for _, p := range products {
		item := productDetailResponse{Product: p}
		if p.CreatedBy != nil {
			item.CreatedByName = actorNames[*p.CreatedBy]
		}
		if p.UpdatedBy != nil {
			item.UpdatedByName = actorNames[*p.UpdatedBy]
		}
		enriched = append(enriched, item)
	}

	envelope := pagination.BuildEnvelope(
		enriched,
		limit,
		productListSort,
		func(p productDetailResponse) []any { return []any{p.ID} },
	)
	c.JSON(http.StatusOK, envelope)
}

func (h *handler) DeleteProduct(c *gin.Context) {
	Id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.AbortWithError(http.StatusBadRequest, err)
		return
	}

	id := uint64(Id)
	ctx := handlerAuditContext(c)
	c.Request = c.Request.WithContext(ctx)

	tx, err := h.DB.BeginTx(ctx, nil)
	if err != nil {
		c.AbortWithError(http.StatusInternalServerError, err)
		return
	}
	defer tx.Rollback()
	qtx := h.queries.WithTx(tx)

	res, err := qtx.DeleteProduct(ctx, db.DeleteProductParams{
		UpdatedBy: actorUserIDPtr(ctx),
		ID:        id,
	})
	if err != nil {
		c.AbortWithError(http.StatusInternalServerError, err)
		return
	}
	affected, err := res.RowsAffected()
	if err != nil {
		c.AbortWithError(http.StatusInternalServerError, err)
		return
	}
	if affected > 0 {
		if err := audit.Record(ctx, tx, audit.Entry{
			EntityType: "product",
			EntityID:   strconv.FormatUint(id, 10),
			Action:     "delete",
			OldValues:  map[string]any{"is_deleted": false},
			NewValues:  map[string]any{"is_deleted": true},
		}); err != nil {
			log.Printf("DeleteProduct audit: %s", sanitizeForLog(err.Error()))
			c.AbortWithError(http.StatusInternalServerError, err)
			return
		}
	}

	if err := tx.Commit(); err != nil {
		c.AbortWithError(http.StatusInternalServerError, err)
		return
	}

	c.Status(http.StatusOK)

}

func (h *handler) GetProduct(c *gin.Context) {
	// user := GetSessionInfo(c)
	Id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.AbortWithError(http.StatusBadRequest, err)
		return
	}

	id := uint64(Id)

	res, err := h.queries.GetProduct(c.Request.Context(), id)
	if err != nil {
		c.AbortWithError(http.StatusInternalServerError, err)
		return
	}

	createdByName, updatedByName := h.resolveActorNames(c.Request.Context(), res.CreatedBy, res.UpdatedBy)
	c.JSON(http.StatusOK, productDetailResponse{
		Product:       res,
		CreatedByName: createdByName,
		UpdatedByName: updatedByName,
	})

}

type SearchProductRequest struct {
	Query string `json:"query" binding:"required"`
	Limit int32  `json:"limit"`
}

func (h *handler) SearchProducts(c *gin.Context) {
	user := GetSessionInfo(c)

	var request SearchProductRequest
	if err := c.BindJSON(&request); err != nil {
		c.AbortWithError(http.StatusBadRequest, err)
		return
	}

	if request.Limit <= 0 || request.Limit > 50 {
		request.Limit = 30
	}

	args := db.SearchProductParams{
		ID:       int32(user.id),
		CONCAT:   request.Query,
		CONCAT_2: request.Query,
		Limit:    request.Limit,
	}

	products, err := h.queries.SearchProduct(c.Request.Context(), args)
	if err != nil {
		c.AbortWithError(http.StatusInternalServerError, err)
		return
	}

	c.JSON(http.StatusOK, products)
}
