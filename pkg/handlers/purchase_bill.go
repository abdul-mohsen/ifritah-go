package handlers

import (
	"database/sql"
	"errors"
	"fmt"
	"ifritah/web-service-gin/pkg/audit"
	db "ifritah/web-service-gin/pkg/db/gen"
	"ifritah/web-service-gin/pkg/model"
	"ifritah/web-service-gin/pkg/observability"
	"ifritah/web-service-gin/pkg/pagination"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-playground/validator/v10"
	"github.com/shopspring/decimal"
	"go.opentelemetry.io/otel/attribute"
)

const (
	purchaseBillPDFRequiredCode         = "PURCHASE_BILL_PDF_REQUIRED"
	purchaseBillPDFSettingErrorCode     = "PURCHASE_BILL_PDF_SETTING_UNAVAILABLE"
	purchaseBillPDFRequiredSettingValue = "required"
	purchaseBillPDFSettingKey           = "pb_pdf_required"
)

func (h *handler) getPurchaseBills(c *gin.Context, args db.GetAllPurchaseBillParams) ([]db.PurchaseBill, error) {
	return h.queries.GetAllPurchaseBill(c.Request.Context(), args)
}

// purchaseBillSetup is the result of beginPurchaseBillTx — everything both
// Create and Update flows need before they shape their own DB params.
type purchaseBillSetup struct {
	request        model.AddPurchaseBillRequest
	session        userSession
	actorID        *int32
	paymentDueDate *time.Time
	effectiveDate  time.Time
	tx             *sql.Tx
	qtx            *db.Queries
}

// beginPurchaseBillTx binds the JSON payload, validates store access, parses
// dates, and opens a transaction. On any failure it writes the appropriate
// 4xx/5xx response and returns ok=false; callers just `return`.
func (h *handler) beginPurchaseBillTx(c *gin.Context, defaultState int32) (*purchaseBillSetup, bool) {
	req := model.AddPurchaseBillRequest{
		State:         defaultState,
		PaymentMethod: 0,
		PaidAmount:    decimal.Zero,
	}
	if err := c.BindJSON(&req); err != nil {
		log.Printf("beginPurchaseBillTx: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": BindError(err)})
		return nil, false
	}
	if !slices.Contains(h.getStoreIds(c), req.StoreId) {
		c.Status(http.StatusBadRequest)
		return nil, false
	}
	eff := time.Now()
	if req.EffectiveDate != nil {
		eff = *req.EffectiveDate
	}
	ctx := handlerAuditContext(c)
	c.Request = c.Request.WithContext(ctx)
	tx, err := h.DB.BeginTx(ctx, nil) //NOSONAR — caller defers tx.Rollback after consuming setup
	if err != nil {
		c.AbortWithError(http.StatusInternalServerError, err)
		return nil, false
	}
	session := GetSessionInfo(c)
	return &purchaseBillSetup{
		request:        req,
		session:        session,
		actorID:        actorUserIDPtrOrFallback(ctx, int32(session.id)),
		paymentDueDate: req.PaymentDueDate,
		effectiveDate:  eff,
		tx:             tx,
		qtx:            h.queries.WithTx(tx),
	}, true
}

func purchaseBillID(c *gin.Context) (uint64, bool) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.AbortWithError(http.StatusBadRequest, err)
		return 0, false
	}
	return uint64(id), true
}

func purchaseBillProducts(request *model.AddPurchaseBillRequest) []model.PurchaseBillProduct {
	// The UI may send IDs for manually entered lines; they must never become
	// inventory-linked or stock-tracked.
	for i := range request.ManualProducts {
		request.ManualProducts[i].ProductId = nil
		request.ManualProducts[i].TrackStock = false
	}
	return append(request.Products, request.ManualProducts...)
}

func updatePurchaseBillError(c *gin.Context, err error) {
	if IsDuplicate(err) {
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{
			"message": "Supplier bill number already exists for this supplier",
		})
		return
	}
	c.AbortWithError(http.StatusBadRequest, err)
}

func addPurchaseBillError(c *gin.Context, err error) {
	log.Printf("AddPurchaseBill: %v", err)
	if IsDuplicate(err) {
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{
			"message": "Supplier bill number already exists for this supplier",
		})
		return
	}
	c.Status(http.StatusBadRequest)
}

func updatePurchaseBillParams(request model.AddPurchaseBillRequest, setup *purchaseBillSetup, id uint64) db.UpdatePurchaseBillParams {
	return db.UpdatePurchaseBillParams{
		EffectiveDate:          setup.effectiveDate,
		PaymentDueDate:         setup.paymentDueDate,
		State:                  request.State,
		Discount:               request.Discount,
		StoreID:                request.StoreId,
		MerchantID:             int32(setup.session.id),
		SupplierID:             request.SupplierId,
		SupplierSequenceNumber: &request.SupplierSequenceNumber,
		ID:                     id,
		PaymentMethod:          request.PaymentMethod,
		DeliverDate:            request.DeliverDate,
		UpdatedBy:              setup.actorID,
	}
}

func addPurchaseBillParams(request model.AddPurchaseBillRequest, setup *purchaseBillSetup) db.AddPurchaseBillParams {
	return db.AddPurchaseBillParams{
		EffectiveDate:          setup.effectiveDate,
		PaymentDueDate:         setup.paymentDueDate,
		State:                  request.State,
		Discount:               request.Discount,
		StoreID:                int32(request.StoreId),
		MerchantID:             int32(setup.session.id),
		SupplierID:             request.SupplierId,
		SupplierSequenceNumber: &request.SupplierSequenceNumber,
		PdfLink:                request.PDFLink,
		PaymentMethod:          request.PaymentMethod,
		DeliverDate:            request.DeliverDate,
		CreatedBy:              setup.actorID,
		UpdatedBy:              setup.actorID,
	}
}

func (h *handler) savePurchaseBillAttachments(id uint64, request model.AddPurchaseBillRequest) {
	var attachments []string
	for _, attachment := range request.Attachments {
		attachments = append(attachments, attachment)
	}
	if request.PDFLink != nil {
		_ = h.SavePurchaseBillAttachments(h.DB, id, *request.PDFLink, attachments)
	}
}

// validatePurchaseBillPDFRequirement is the authoritative PDF requirement
// check for purchase-bill creation. The frontend setting is only advisory:
// this check must use the persisted backend value immediately before insert.
func (h *handler) validatePurchaseBillPDFRequirement(c *gin.Context, request model.AddPurchaseBillRequest) bool {
	raw, err := h.queries.GetSettingValue(c.Request.Context(), purchaseBillPDFSettingKey)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		log.Printf("validatePurchaseBillPDFRequirement: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{
			"code":   purchaseBillPDFSettingErrorCode,
			"detail": "تعذر التحقق من إعداد ملف فاتورة الشراء",
			"field":  "pdf_link",
		})
		return false
	}

	// A missing, blank, or unknown setting fails closed. The documented
	// default is required, so a settings read must never silently weaken it.
	setting := strings.ToLower(strings.TrimSpace(raw))
	required := setting == "" || setting == purchaseBillPDFRequiredSettingValue
	if !required {
		return true
	}

	if request.PDFLink != nil && strings.TrimSpace(*request.PDFLink) != "" {
		return true
	}

	c.JSON(http.StatusBadRequest, gin.H{
		"code":   purchaseBillPDFRequiredCode,
		"detail": "يرجى رفع ملف فاتورة الشراء (PDF)",
		"field":  "pdf_link",
	})
	return false
}

func recordPurchaseBillStockMovements(qtx *db.Queries, c *gin.Context, id uint64,
	request model.AddPurchaseBillRequest, enforcement string, userID int32) error {
	if enforcement == model.StockEnforcementDisable || request.State <= 0 {
		return nil
	}
	return recordPurchaseMovements(
		qtx, c, id, request.StoreId,
		request.SupplierSequenceNumber,
		enforcement, userID,
	)
}

func finalizePurchaseBill(h *handler, c *gin.Context, setup *purchaseBillSetup, id uint64,
	request model.AddPurchaseBillRequest, enforcement, operation string) bool {
	if err := addProductToBillPurchase(h, setup.qtx, c, purchaseBillProducts(&request), id, request.StoreId,
		enforcement != model.StockEnforcementDisable && request.State > 0); err != nil {
		log.Printf("%s: %s", operation, sanitizeForLog(err.Error()))
		c.Status(http.StatusBadRequest)
		return false
	}
	if err := setup.qtx.RefreshPurchaseBillTotals(c.Request.Context(), id); err != nil {
		log.Printf("%s refresh totals: %v", operation, err)
		c.AbortWithError(http.StatusInternalServerError, err)
		return false
	}
	if err := recordPurchaseBillStockMovements(setup.qtx, c, id, request, enforcement, int32(setup.session.id)); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"detail": err.Error(), "type": "stock_error"})
		return false
	}
	auditAction := "create"
	if operation == "UpdatePurchaseBill" {
		auditAction = "update"
	}
	if err := audit.Record(handlerAuditContext(c), setup.tx, audit.Entry{
		StoreID:    uint64FromInt32Ptr(request.StoreId),
		EntityType: "purchase_bill",
		EntityID:   strconv.FormatUint(id, 10),
		Action:     auditAction,
		NewValues: map[string]any{
			"supplier_id":              request.SupplierId,
			"supplier_sequence_number": request.SupplierSequenceNumber,
			"store_id":                 request.StoreId,
			"state":                    request.State,
			"discount":                 request.Discount.String(),
			"payment_method":           request.PaymentMethod,
			"line_count":               len(request.Products) + len(request.ManualProducts),
		},
	}); err != nil {
		log.Printf("%s audit: %v", operation, err)
		c.AbortWithError(http.StatusInternalServerError, err)
		return false
	}
	if err := setup.tx.Commit(); err != nil {
		c.AbortWithError(http.StatusInternalServerError, err)
		return false
	}
	return true
}

func (h *handler) UpdatePurchaseBill(c *gin.Context) {
	id, valid := purchaseBillID(c)
	if !valid {
		return
	}
	setup, ok := h.beginPurchaseBillTx(c, 3)
	if !ok {
		return
	}
	request := setup.request
	defer setup.tx.Rollback()
	enforcement := h.getStockEnforcementMode(c)

	if err := setup.qtx.UpdatePurchaseBill(c.Request.Context(), updatePurchaseBillParams(request, setup, id)); err != nil {
		updatePurchaseBillError(c, err)
		return
	}
	if enforcement != model.StockEnforcementDisable {
		if err := h.reversePurchaseMovements(setup.qtx, c, id, int32(setup.session.id)); err != nil {
			log.Printf("UpdatePurchaseBill: %v", err)
			c.JSON(http.StatusBadRequest, gin.H{"detail": err.Error(), "type": "stock_error"})
			return
		}
	}
	if err := setup.qtx.DeleteProductPurchaseBill(c.Request.Context(), id); err != nil {
		c.AbortWithError(http.StatusBadRequest, err)
		return
	}
	if !finalizePurchaseBill(h, c, setup, id, request, enforcement, "UpdatePurchaseBill") {
		return
	}
	c.Status(http.StatusOK)
}

func (h *handler) AddPurchaseBill(c *gin.Context) {
	setup, ok := h.beginPurchaseBillTx(c, 3)
	if !ok {
		return
	}
	request := setup.request
	request.State = 3
	defer setup.tx.Rollback()
	if !h.validatePurchaseBillPDFRequirement(c, request) {
		return
	}
	enforcement := h.getStockEnforcementMode(c)

	res, err := setup.qtx.AddPurchaseBill(c.Request.Context(), addPurchaseBillParams(request, setup))
	if err != nil {
		addPurchaseBillError(c, err)
		return
	}
	insertedID, err := res.LastInsertId()
	if err != nil {
		log.Printf("AddPurchaseBill: %v", err)
		c.Status(http.StatusBadRequest)
		return
	}
	id := uint64(insertedID)
	if !finalizePurchaseBill(h, c, setup, id, request, enforcement, "AddPurchaseBill") {
		return
	}
	h.savePurchaseBillAttachments(id, request)
	c.Status(http.StatusCreated)
}

func (h *handler) CheckPurchaseBillDuplicate(c *gin.Context) {
	request := model.PurchaseBillDuplicateCheckRequest{}
	if err := c.BindJSON(&request); err != nil {
		log.Printf("CheckPurchaseBillDuplicate: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": BindError(err)})
		return
	}

	userSession := GetSessionInfo(c)
	purchaseBillID, err := h.queries.GetPurchaseBillDuplicateBySupplierSequence(c.Request.Context(), db.GetPurchaseBillDuplicateBySupplierSequenceParams{
		UserID:                 int32(userSession.id),
		SupplierID:             request.SupplierId,
		SupplierSequenceNumber: &request.SupplierSequenceNumber,
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			c.JSON(http.StatusOK, model.PurchaseBillDuplicateCheckResponse{Exists: false})
			return
		}

		log.Printf("CheckPurchaseBillDuplicate: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{
			"error": "unable to verify duplicate purchase bill",
		})
		return
	}

	c.JSON(http.StatusOK, model.PurchaseBillDuplicateCheckResponse{
		Exists:         true,
		PurchaseBillId: &purchaseBillID,
	})
}

func addProductToBillPurchase(h *handler, tx *db.Queries, c *gin.Context, products []model.PurchaseBillProduct,
	billID uint64, storeID int32, recordStockMovement bool) error {

	canOverridePrice := canOverrideSellingPrice(c)

	for _, product := range products {
		inventoryProductID, err := purchaseInventoryProduct(h, tx, c, product, storeID, recordStockMovement, canOverridePrice)
		if err != nil {
			return err
		}
		if err := tx.AddProductToBillPurchase(c.Request.Context(), db.AddProductToBillPurchaseParams{
			ProductID:   inventoryProductID,
			Name:        &product.Name,
			Price:       product.Price,
			CostPrice:   product.CostPrice,
			ShelfNumber: product.ShelfNumber,
			Quantity:    product.Quantity,
			BillID:      billID,
		}); err != nil {
			return err
		}
	}
	return nil
}

// canOverrideSellingPrice reports whether the acting user is allowed to set
// a catalog product's selling price directly from a purchase-bill line.
// Employees never get this: their new products fall back to the store's
// default_markup_percentage setting (see resolveNewProductSellingPrice).
func canOverrideSellingPrice(c *gin.Context) bool {
	role := c.GetString("user_role")
	return role == RoleAdmin || role == RoleManager
}

// resolveNewProductSellingPrice decides the selling price for a brand-new
// store product created from a purchase-bill line. admin/manager may supply
// an explicit SellingPrice; anyone else (or an admin/manager who left it
// blank) gets CostPrice marked up by the store's default_markup_percentage
// setting.
func (h *handler) resolveNewProductSellingPrice(c *gin.Context, product model.PurchaseBillProduct, canOverridePrice bool) decimal.Decimal {
	if canOverridePrice && product.SellingPrice != nil {
		return *product.SellingPrice
	}
	return product.CostPrice.Mul(decimal.NewFromInt(100).Add(h.getDefaultMarkupPercentage(c)).Div(decimal.NewFromInt(100)))
}

// getDefaultMarkupPercentage reads the owner-configured
// default_markup_percentage inventory setting (a plain percentage, e.g. "20"
// for 20%). Missing/invalid values fall back to 0% (selling price ==
// cost price) rather than guessing a margin on the store's behalf.
func (h *handler) getDefaultMarkupPercentage(c *gin.Context) decimal.Decimal {
	raw, err := h.queries.GetSettingValue(c.Request.Context(), "default_markup_percentage")
	if err != nil {
		return decimal.Zero
	}
	pct, err := decimal.NewFromString(strings.TrimSpace(raw))
	if err != nil || pct.IsNegative() {
		return decimal.Zero
	}
	return pct
}

func purchaseInventoryProduct(h *handler, tx *db.Queries, c *gin.Context, product model.PurchaseBillProduct,
	storeID int32, recordStockMovement bool, canOverridePrice bool) (*uint64, error) {
	if !product.TrackStock {
		return nil, nil
	}
	if product.ProductId != nil && *product.ProductId > 0 {
		return updatePurchaseInventoryProduct(tx, c, product, storeID, recordStockMovement, canOverridePrice)
	}
	return createPurchaseInventoryProduct(h, tx, c, product, storeID, recordStockMovement, canOverridePrice)
}

func updatePurchaseInventoryProduct(tx *db.Queries, c *gin.Context, product model.PurchaseBillProduct,
	storeID int32, recordStockMovement bool, canOverridePrice bool) (*uint64, error) {
	existing, err := tx.GetProduct(c.Request.Context(), uint64(*product.ProductId))
	if err != nil {
		return nil, fmt.Errorf("store product %d not found: %w", *product.ProductId, err)
	}
	if existing.StoreID != storeID {
		return nil, fmt.Errorf("store product %d does not belong to the selected store", *product.ProductId)
	}
	quantity := existing.Quantity
	if !recordStockMovement {
		quantity = quantity.Add(product.Quantity)
	}
	shelfNumber := product.ShelfNumber
	if shelfNumber == nil {
		shelfNumber = existing.ShelfNumber
	}
	// The catalog selling price is preserved unless an admin/manager
	// explicitly overrides it from the purchase-bill line.
	price := existing.Price
	if canOverridePrice && product.SellingPrice != nil {
		price = *product.SellingPrice
	}
	if _, err := tx.UpdateProduct(c.Request.Context(), db.UpdateProductParams{
		ID:          existing.ID,
		Quantity:    quantity,
		Price:       price,
		CostPrice:   product.CostPrice,
		ShelfNumber: shelfNumber,
		UpdatedBy:   actorUserIDPtr(c.Request.Context()),
	}); err != nil {
		return nil, fmt.Errorf("update store product %d: %w", existing.ID, err)
	}
	productID := existing.ID
	return &productID, nil
}

func createPurchaseInventoryProduct(h *handler, tx *db.Queries, c *gin.Context, product model.PurchaseBillProduct,
	storeID int32, recordStockMovement bool, canOverridePrice bool) (*uint64, error) {
	quantity := decimal.Zero
	if !recordStockMovement {
		quantity = product.Quantity
	}
	actor := actorUserIDPtr(c.Request.Context())
	result, err := tx.AddProduct(c.Request.Context(), db.AddProductParams{
		ArticleID:   nil,
		Quantity:    quantity,
		Price:       h.resolveNewProductSellingPrice(c, product, canOverridePrice),
		CostPrice:   product.CostPrice,
		ShelfNumber: product.ShelfNumber,
		StoreID:     storeID,
		Name:        &product.Name,
		CreatedBy:   actor,
		UpdatedBy:   actor,
	})
	if err != nil {
		return nil, fmt.Errorf("create store product %q: %w", product.Name, err)
	}
	productID, err := result.LastInsertId()
	if err != nil {
		return nil, err
	}
	id := uint64(productID)
	return &id, nil
}

const purchaseBillListSort = "-effective_date"

// purchaseBillSortCmp removed: sort over the current page is now
// FE-driven (BE returns rows in canonical keyset order only).

func (h *handler) GetAllPurchaseBill(c *gin.Context) {

	userSession := GetSessionInfo(c)

	var storeIds []int
	for _, value := range h.getStores(userSession) {
		storeIds = append(storeIds, value.Id)
	}

	request := model.BillRequestFilter{}

	if err := c.BindJSON(&request); err != nil {
		log.Printf("GetAllPurchaseBill: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": BindError(err)})
		return
	}

	listReq := pagination.ListRequest{
		Limit:      request.Limit,
		Cursor:     request.Cursor,
		Sort:       request.Sort,
		Dir:        request.Dir,
		Query:      request.Query,
		PageNumber: request.Page,
		PageSize:   request.PageSize,
	}
	if err := listReq.Validate(purchaseBillListSort); err != nil {
		log.Printf("GetAllPurchaseBill: %v", err)
		c.Status(http.StatusBadRequest)
		return
	}

	if len(request.StoreIds) == 0 {
		request.StoreIds = storeIds
	}
	if len(request.StoreIds) == 0 {
		c.JSON(http.StatusOK, pagination.Envelope[db.PurchaseBill]{Items: []db.PurchaseBill{}})
		return
	}
	if !allStoresAllowed(request.StoreIds, storeIds) {
		c.Status(http.StatusBadRequest)
		return
	}

	cur, _ := listReq.DecodedCursor()
	cursorDate, cursorID, ok := cursorDateAndID(cur)
	if !ok {
		log.Printf("GetAllPurchaseBill: malformed cursor")
		c.Status(http.StatusBadRequest)
		return
	}

	limit := listReq.EffectiveLimit()

	queryLike, querySeqExact := buildLikeAndDigitsExact(request.Query)
	stateFilter := nonNegativeStateFilter(request.State)

	seqPrefix := buildPlainPrefixFilter(request.SequenceNumber)
	supplierSeqPrefix := buildPlainPrefixFilter(request.SupplierSequenceNumber)
	phonePrefix := buildPlainPrefixFilter(request.Phone)

	bill, err := h.getPurchaseBills(c, db.GetAllPurchaseBillParams{
		ID:                int32(userSession.id),
		StateFilter:       stateFilter,
		QueryLike:         queryLike,
		QuerySeqExact:     querySeqExact,
		SeqPrefix:         seqPrefix,
		SupplierSeqPrefix: supplierSeqPrefix,
		PhonePrefix:       phonePrefix,
		CursorDate:        cursorDate,
		CursorID:          cursorID,
		Limit:             int32(limit + 1),
	})
	if err != nil {
		log.Printf("GetAllPurchaseBill: %v", err)
		c.AbortWithStatus(http.StatusInternalServerError)
		return
	}

	envelope := pagination.BuildEnvelope(
		bill,
		limit,
		purchaseBillListSort,
		func(b db.PurchaseBill) []any {
			return []any{b.EffectiveDate.UTC().Format(time.RFC3339Nano), b.ID}
		},
	)
	c.JSON(http.StatusOK, envelope)
}

func (h *handler) GetPurchaseBillDetail(c *gin.Context) {

	userSession := GetSessionInfo(c)

	Id, err := strconv.ParseInt(c.Param("id"), 10, 64)

	if err != nil {
		c.AbortWithError(http.StatusBadRequest, err)
		return
	}

	id := uint64(Id)

	args := db.GetPurchaseBillDetailParams{
		ID:   int32(userSession.id),
		ID_2: id,
	}

	b, err := h.queries.GetPurchaseBillDetail(c.Request.Context(), args)

	if err != nil {
		c.AbortWithError(http.StatusBadRequest, err)
		return
	}

	xProducts, err := h.queries.GetPurchaseBillProducts(c.Request.Context(), id)

	if err != nil {
		c.AbortWithError(http.StatusInternalServerError, err)
		return
	}

	products := make(map[int8][]db.PurchaseBillProduct)
	for _, p := range xProducts {
		products[p.Type] = append(products[p.Type], p)
	}

	a, err := h.queries.GetPurchaseBillAttachments(c.Request.Context(), id)
	if err != nil {
		c.AbortWithError(http.StatusInternalServerError, err)
		return
	}
	var attachments []string
	for _, x := range a {
		attachments = append(attachments, "/api/v2/files/"+x.FileKey)
	}

	if b.PdfLink != nil {
		*b.PdfLink = "/api/v2/files/" + *b.PdfLink
	}

	createdByName, updatedByName := h.resolveActorNames(c.Request.Context(), b.CreatedBy, b.UpdatedBy)
	bill := model.PurchaseBill{
		Id:                     b.ID,
		SupplierId:             b.SupplierID,
		SupplierSequenceNumber: b.SupplierSequenceNumber,
		EffectiveDate:          b.EffectiveDate,
		PaymentDueDate:         b.PaymentDueDate,
		State:                  3,
		StoreId:                b.StoreID,
		MerchantId:             int(b.MerchantID),
		Products:               products[0],
		ManualProducts:         products[1],
		Discount:               b.Discount.Round(2).String(),
		TotalBeforeVAT:         b.TotalBeforeVat.Round(2).String(),
		TotalVAT:               b.TotalVat.Round(2).String(),
		Total:                  b.Total.Round(2).String(),
		PDFLink:                b.PdfLink,
		Attachments:            attachments,
		CreatedBy:              b.CreatedBy,
		UpdatedBy:              b.UpdatedBy,
		CreatedByName:          createdByName,
		UpdatedByName:          updatedByName,
		CreatedAt:              b.CreatedAt,
		UpdatedAt:              b.UpdatedAt,
	}
	c.JSON(http.StatusOK, bill)
}

func (h *handler) DeletePurchaseBillDetail(c *gin.Context) {

	idStr := c.Param("id")
	PbID, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		c.AbortWithError(http.StatusBadRequest, err)
		return
	}
	pbID := uint64(PbID)

	userSession := GetSessionInfo(c)
	ctx := handlerAuditContext(c)
	c.Request = c.Request.WithContext(ctx)
	observability.EnrichSpan(ctx,
		attribute.String("erp.doc_type", "purchase_bill"),
		attribute.String("erp.doc_id", strconv.FormatUint(pbID, 10)),
	)

	tx, err := h.DB.BeginTx(ctx, nil)
	if err != nil {
		c.AbortWithError(http.StatusInternalServerError, err)
		return
	}
	defer tx.Rollback()
	qtx := h.queries.WithTx(tx)

	prevState, stateErr := qtx.GetPurchaseBillStateForUpdate(ctx, pbID)
	if errors.Is(stateErr, sql.ErrNoRows) {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	if stateErr != nil {
		c.AbortWithError(http.StatusInternalServerError, stateErr)
		return
	}

	// ── Stock tracking: reverse stock BEFORE deleting (need PB data intact) ──
	if err := h.reversePurchaseMovements(qtx, c, pbID, int32(userSession.id)); err != nil {
		log.Printf("DeletePurchaseBillDetail: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{
			"detail": err.Error(),
			"type":   "stock_error",
		})
		return
	}

	// Soft-delete the purchase bill
	res, err := qtx.SoftDeletePurchaseBill(ctx, db.SoftDeletePurchaseBillParams{
		UpdatedBy: actorUserIDPtrOrFallback(ctx, int32(userSession.id)),
		ID:        pbID,
	})
	if err != nil {
		c.AbortWithError(http.StatusBadRequest, err)
		return
	}

	affectedRows, err := res.RowsAffected()
	if err != nil {
		c.AbortWithError(http.StatusInternalServerError, err)
		return
	}

	if affectedRows == 0 {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}

	if err := audit.Record(ctx, tx, audit.Entry{
		EntityType: "purchase_bill",
		EntityID:   strconv.FormatUint(pbID, 10),
		Action:     "delete",
		OldValues:  map[string]any{"state": prevState},
		NewValues:  map[string]any{"state": -1},
	}); err != nil {
		log.Printf("DeletePurchaseBillDetail audit: %v", err)
		c.AbortWithError(http.StatusInternalServerError, err)
		return
	}

	if err := tx.Commit(); err != nil {
		c.AbortWithError(http.StatusInternalServerError, err)
		return
	}

	c.Status(http.StatusOK)
}

func BindError(err error) string {
	var ve validator.ValidationErrors
	if errors.As(err, &ve) {
		first := ve[0]
		return fmt.Sprintf("%s, is %s", first.Field(), first.Tag())
	}

	msg := err.Error()
	if idx := strings.IndexByte(msg, '\n'); idx != -1 {
		msg = msg[:idx]
	}
	return msg
}
