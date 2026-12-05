package handlers

// ============================================================================
// COMPLETE FILE: pkg/handlers/bill.go (with stock tracking integrated)
// ============================================================================
// Copy this file to replace: pkg/handlers/bill.go
//
// Stock changes vs original:
//   1. AddBill        — calls recordSaleMovements() before tx.Commit
//   2. SubmitDraftBill — calls recordSaleMovements() before tx.Commit
//   3. DeleteBillDetail — wrapped in tx, calls reverseSaleMovements() before soft-delete
//
// All other functions are unchanged from the original.
// ============================================================================

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"ifritah/web-service-gin/pkg/audit"
	db "ifritah/web-service-gin/pkg/db/gen"
	"ifritah/web-service-gin/pkg/model"
	"ifritah/web-service-gin/pkg/observability"
	"ifritah/web-service-gin/pkg/pagination"
	"log"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/abdul-mohsen/go-arabic-pdf-lib/pkg/invoice"
	"github.com/abdul-mohsen/go-arabic-pdf-lib/pkg/models"
	"github.com/abdul-mohsen/go-arabic-pdf-lib/pkg/pdf"
	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel/attribute"
)

// checkBillStoreAccess returns true when the caller has access to the given
// store; otherwise it writes a 400 response and returns false.
func (h *handler) checkBillStoreAccess(c *gin.Context, storeID int32) bool {
	storeIds := h.getStoreIds(c)
	if !slices.Contains(storeIds, storeID) {
		c.Status(http.StatusBadRequest)
		return false
	}
	return true
}

// checkStoreBelongsToBranch returns true when the store is in the given branch. A store with no branch, or one of another branch, gets
// a 400 response and false. The sale is signed with its envelope's branch, so the store must match it.
func (h *handler) checkStoreBelongsToBranch(c *gin.Context, storeID int32, branchID uint32) bool {
	storeBranch, err := h.queries.GetStoreBranchID(c.Request.Context(), storeID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		c.AbortWithError(http.StatusInternalServerError, err)
		return false
	}
	if storeBranch == nil || *storeBranch != branchID {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"message": "store does not belong to the branch"})
		return false
	}
	return true
}

// effectiveDateOr returns ed when supplied, otherwise time.Now().
func effectiveDateOr(ed *time.Time) time.Time {
	if ed != nil {
		return *ed
	}
	return time.Now()
}

// billListSort is the canonical sort spec for the bill list. Cursor
// validation rejects any client-supplied sort that doesn't match this.
const billListSort = "-effective_date"

// errGetBills is the log-prefix format used by every error path in
// GetBills (Sonar S1192).
const errGetBills = "GetBills: %v"

// billCursorKeys is the keyset extractor BuildEnvelope uses to mint
// the next-page cursor. (effective_date, id, is_credit) — the
// is_credit tiebreaker is required because credit-note variants
// share the bill's id and date in the UNION-ALL output.
func billCursorKeys(r db.GetAllBillRow) []any {
	return []any{
		r.EffectiveDate.UTC().Format(time.RFC3339Nano),
		r.ID,
		r.IsCredit,
	}
}

func (h *handler) GetBills(c *gin.Context) {

	userSession := GetSessionInfo(c)
	scope, ok := h.requireBillScope(c)
	if !ok {
		return
	}

	var storeIds []int
	if scope.enforced {
		for _, id := range scope.storeIDs {
			storeIds = append(storeIds, int(id))
		}
	} else {
		for _, value := range h.getStores(userSession) {
			storeIds = append(storeIds, value.Id)
		}
	}

	request := model.BillRequestFilter{}

	if err := c.BindJSON(&request); err != nil {
		log.Printf(errGetBills, err)
		c.Status(http.StatusBadRequest)
		return
	}

	// Build a ListRequest view to hand to the shared validator. It
	// shares the same wire keys (limit/cursor/sort/page_size/...).
	listReq := pagination.ListRequest{
		Limit:      request.Limit,
		Cursor:     request.Cursor,
		Sort:       request.Sort,
		Dir:        request.Dir,
		Query:      request.Query,
		PageNumber: request.Page,
		PageSize:   request.PageSize,
	}
	if err := listReq.Validate(billListSort); err != nil {
		log.Printf(errGetBills, err)
		c.Status(http.StatusBadRequest)
		return
	}

	// store_ids is a filter, not a primary key. When omitted, default to
	// every store the caller can access. Truly no accessible stores means
	// "empty result", not "bad request".
	if len(request.StoreIds) == 0 {
		request.StoreIds = storeIds
	}
	if len(request.StoreIds) == 0 {
		c.JSON(http.StatusOK, pagination.Envelope[db.GetAllBillRow]{Items: []db.GetAllBillRow{}})
		return
	}
	if !allStoresAllowed(request.StoreIds, storeIds) {
		c.Status(http.StatusBadRequest)
		return
	}

	queryNameLike, queryPhoneDigits := buildBillSearchParams(request.Query)
	stateFilter := nonNegativeStateFilter(request.State)
	phonePrefix := buildPlainPrefixFilter(request.Phone)
	seqPrefix := buildPlainPrefixFilter(request.SequenceNumber)

	cur, _ := listReq.DecodedCursor()
	cursorDate, cursorID, cursorIsCredit, ok := decodeBillCursor(cur)
	if !ok {
		log.Printf("GetBills: cursor missing date, id or is_credit")
		c.Status(http.StatusBadRequest)
		return
	}

	limit := listReq.EffectiveLimit()

	var cursorIsCreditArg sql.NullInt64
	if cursorIsCredit != nil {
		cursorIsCreditArg = sql.NullInt64{Int64: int64(*cursorIsCredit), Valid: true}
	}

	args := db.GetAllBillParams{
		StoreIds:         int32StoreIDs(request.StoreIds),
		MerchantID:       scope.merchantID,
		StateFilter:      stateFilter,
		QueryNameLike:    queryNameLike,
		QueryPhoneDigits: queryPhoneDigits,
		PhonePrefix:      phonePrefix,
		SeqPrefix:        seqPrefix,
		CursorDate:       cursorDate,
		CursorID:         cursorID,
		CursorIsCredit:   cursorIsCreditArg,
		CursorIsCredit_2: cursorIsCreditArg,
		Limit:            int32(limit + 1),
	}
	bills, err := h.queries.GetAllBill(c.Request.Context(), args)
	if err != nil {
		log.Printf(errGetBills, err)
		c.AbortWithError(http.StatusInternalServerError, err)
		return
	}

	envelope := pagination.BuildEnvelope(bills, limit, billListSort, billCursorKeys)
	c.JSON(http.StatusOK, envelope)
}

func CalSubtotal(subTotal *big.Float, price string, quantity int) error {
	_price, success := stringToBigFloat(price)
	if !success || quantity <= 0 {
		return fmt.Errorf("invalid product")
	}
	_quantity := big.NewFloat(float64(quantity))
	cost := new(big.Float).Mul(_price, _quantity)
	subTotal = subTotal.Add(cost, subTotal)
	return nil
}

func addProductToBill(qtx *db.Queries, c *gin.Context, products []model.BillProduct, billId uint64) error {
	for _, product := range products {

		args := db.AddProductToBillParams{
			Name:      &product.Name,
			ProductID: product.ProductId,
			Price:     product.Price,
			Quantity:  product.Quantity,
			PartName:  &product.PartName,
			BillID:    billId,
			Discount:  product.Discount,
		}
		err := qtx.AddProductToBill(c.Request.Context(), args)
		if err != nil {
			return err
		}
	}

	return nil
}

func parseBillID(rawID string) (uint64, error) {
	billID, err := strconv.ParseUint(rawID, 10, 64)
	if err != nil || billID == 0 {
		return 0, fmt.Errorf("invalid bill id")
	}
	return billID, nil
}

func int32StoreIDs(ids []int) []int32 {
	out := make([]int32, 0, len(ids))
	for _, id := range ids {
		out = append(out, int32(id))
	}
	return out
}

func (h *handler) getBillDetailByID(ctx context.Context, id uint64, scope billVisibilityScope) (model.Bill, []model.BillProductResponse, error) {
	bill, err := h.queries.GetBillPDFByID(ctx, scope.billPDFParams(id))
	if err != nil {
		return model.Bill{}, nil, err
	}
	dbProducts, err := h.queries.GetBillProductByBillID(ctx, bill.ID)
	if err != nil {
		return model.Bill{}, nil, err
	}
	var xProducts []model.BillProductResponse
	for _, product := range dbProducts {
		name := "ERR"
		if product.Name != nil {
			name = *product.Name
		} else if product.ProductID != nil {
			name = fmt.Sprint(product.ProductID)
		} else {
			return model.Bill{}, nil, fmt.Errorf("bill product has no name or product id")
		}

		u := ""
		if product.PartName == nil {

			product.PartName = &u
		}

		product := model.BillProductResponse{
			Name:           name,
			PartName:       *product.PartName,
			Quantity:       product.Quantity.Round(1).String(),
			Price:          product.Price.Round(2).String(),
			Discount:       product.Discount.Round(2).String(),
			TotalBeforeVAT: product.TotalBeforeVat.Round(2).String(),
			TotalVAT:       product.VatTotal.Round(2).String(),
			Total:          product.TotalIncludingVat.Round(2).String(),
			Type:           product.Type,
		}
		xProducts = append(xProducts, product)
	}

	products := make(map[int8][]model.BillProductResponse)
	for _, p := range xProducts {
		products[p.Type] = append(products[p.Type], p)
	}

	// TODO: @ssda Review it
	VatRegistrationNumber := ""
	if bill.VatRegistrationNumber != nil {
		VatRegistrationNumber = *bill.VatRegistrationNumber
	}

	// TODO @ssda fix this
	AddressName := "ﺍﻟﻤﺒﺮﺯ, ﺣﻲ ﺍﻟﺮﺍﺷﺪﻳﺔ ﺍﻟﺜﺎﻟﺚ, Abdullah Ibn Muaeqil"
	// if bill.AddressName != nil {
	// 	AddressName = *bill.AddressName
	// }

	StoreName := ""
	if bill.StoreName != nil {
		StoreName = *bill.StoreName
	}
	CommercialRegistrationNumber := ""

	if bill.CommercialRegistrationNumber != nil {
		CommercialRegistrationNumber = *bill.CommercialRegistrationNumber
	}

	maintenanceCost := "0.0"
	if len(products[2]) != 0 {
		maintenanceCost = products[2][0].Price

	}
	var client *db.Client = nil

	if bill.ClientID != nil {
		Client, err := h.queries.GetClientByID(ctx, uint32(*bill.ClientID))
		if err != nil {
			log.Printf("getBillDetailByID: %v", err)
		} else {
			client = &Client
		}
	}
	createdByName, updatedByName := h.resolveActorNames(ctx, bill.CreatedBy, bill.UpdatedBy)
	return model.Bill{
		Id:                           bill.ID,
		EffectiveDate:                bill.EffectiveDate,
		PaymentDueDate:               bill.PaymentDueDate,
		State:                        bill.State,
		VatRegistration:              VatRegistrationNumber,
		Address:                      AddressName,
		StoreName:                    StoreName,
		CompanyName:                  bill.CompanyName,
		SequenceNumber:               bill.SequenceNumber,
		StoreId:                      bill.StoreID,
		MerchantId:                   bill.MerchantID,
		MaintenanceCost:              maintenanceCost,
		Note:                         bill.Note,
		UserName:                     bill.Username,
		UserPhoneNumber:              bill.UserPhoneNumber,
		Products:                     products[0],
		ManualProducts:               products[1],
		CreditState:                  bill.CreditState,
		CreditNote:                   bill.CreditNote,
		QRCode:                       bill.QrCode,
		Discount:                     bill.Discount.Round(2).String(),
		TotalBeforeVAT:               bill.TotalBeforeVat.Round(2).String(),
		TotalVAT:                     bill.TotalVat.Round(2).String(),
		Total:                        bill.Total.Round(2).String(),
		CommercialRegistrationNumber: CommercialRegistrationNumber,
		CreditID:                     bill.CreditID,
		Client:                       client,
		ClientID:                     bill.ClientID,
		// `type` was historically the "is the bill issued to a registered
		// client" flag (B2B) vs an anonymous walk-in (B2C). It is fully
		// derivable from the presence of client_id, so do that here instead
		// of leaving the field as the zero value.
		Type:          bill.ClientID != nil,
		PaymentMethod: bill.PaymentMethod,
		DeliverDate:   bill.DeliverDate,
		BranchID:      bill.BranchID,
		CreatedBy:     bill.CreatedBy,
		UpdatedBy:     bill.UpdatedBy,
		CreatedByName: createdByName,
		UpdatedByName: updatedByName,
		CreatedAt:     bill.CreatedAt,
		UpdatedAt:     bill.UpdatedAt,
	}, xProducts, nil

}

func (h *handler) getBillDetail(c *gin.Context) (model.Bill, []model.BillProductResponse) {
	scope, ok := h.requireBillScope(c)
	if !ok {
		return model.Bill{}, nil
	}

	billID, err := parseBillID(c.Param("id"))
	if err != nil {
		log.Printf("getBillDetail: %v", err)
		c.AbortWithError(http.StatusBadRequest, err)
		return model.Bill{}, nil
	}

	bill, products, err := h.getBillDetailByID(c.Request.Context(), billID, scope)
	if err != nil {
		log.Printf("getBillDetail: %v", err)
		if errors.Is(err, sql.ErrNoRows) {
			c.AbortWithStatus(http.StatusNotFound)
		} else {
			c.AbortWithError(http.StatusInternalServerError, err)
		}
		return model.Bill{}, nil
	}

	return bill, products
}

func (h *handler) GetBillDetail(c *gin.Context) {

	bill, _ := h.getBillDetail(c)
	if c.IsAborted() {
		return
	}

	c.JSON(http.StatusOK, bill)
}

func (h *handler) GetBillPDF(c *gin.Context) {
	scope, ok := h.requireBillScope(c)
	if !ok {
		return
	}

	// Validate id is a positive integer before composing a path with it.
	// Path-traversal hardening (Sonar gosecurity:S2083): the param feeds
	// filepath.Join below, so any value containing path separators or
	// `..` segments could escape the downloads directory.
	billID, err := parseBillID(c.Param("id"))
	if err != nil {
		log.Printf("GetBillPDF: %v", err)
		c.Status(http.StatusBadRequest)
		return
	}
	id := strconv.FormatUint(billID, 10)

	filename := filepath.Join("/var", "www", "html", "downloads", id+".pdf")
	if true {
		pdfBytes, _, err := h.buildBillPDFBytes(c.Request.Context(), billID, scope)
		if err != nil {
			log.Printf("GetBillPDF: %v", err)
			if errors.Is(err, sql.ErrNoRows) {
				c.Status(http.StatusNotFound)
				return
			}
			c.Status(http.StatusInternalServerError)
			return
		}

		if err := os.WriteFile(filename, pdfBytes, 0644); err != nil {
			c.Header("X-Cache-Warning", err.Error())
		}

		c.Header("X-Cache", "MISS")
	}
	c.Header("X-Cache", "HIT")

	c.File(filename)

}

func (h *handler) buildBillPDFBytes(ctx context.Context, billID uint64, scope billVisibilityScope) ([]byte, model.Bill, error) {
	bill, products, err := h.getBillDetailByID(ctx, billID, scope)
	if err != nil {
		return nil, model.Bill{}, err
	}

	pdfBytes, err := h.renderBillPDFBytes(bill, products)
	if err != nil {
		return nil, model.Bill{}, err
	}

	return pdfBytes, bill, nil
}

func generateBillPDFBytes(bill model.Bill, products []model.BillProductResponse) ([]byte, error) {
	return pdf.GenerateInvoiceBytes(buildBillInvoice(bill, products), "fonts")
}

func buildBillInvoice(bill model.Bill, products []model.BillProductResponse) invoice.Invoice {
	for i := range products {
		if products[i].Name == model.MaintenanceCost {
			products[i].Name = "تكلفة الصيانة"
		}
	}

	if bill.Client == nil {
		return b2cInvoice(true, models.PaperThermal, bill, products).
			WithType(models.InvoiceTypeB2C).
			Build()
	}

	return b2bInvoice(true, models.PaperA4, bill, products, *bill.Client).
		WithType(models.InvoiceTypeB2B).
		Build()
}

type creditBillDetailResponse struct {
	db.GetCreditBillByIDRow
	CreatedByName string `json:"created_by_name,omitempty"`
	UpdatedByName string `json:"updated_by_name,omitempty"`
}

func (h *handler) GetBillCreditDetail(c *gin.Context) {

	scope, ok := h.requireBillScope(c)
	if !ok {
		return
	}

	id, err := parseBillID(c.Param("id"))
	if err != nil {
		c.AbortWithError(http.StatusBadRequest, err)
		return
	}

	bill, err := h.queries.GetCreditBillByID(c.Request.Context(), scope.creditBillParams(id))

	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			c.AbortWithStatus(http.StatusNotFound)
		} else {
			c.AbortWithError(http.StatusInternalServerError, err)
		}
		return
	}

	createdByName, updatedByName := h.resolveActorNames(c.Request.Context(), bill.CreatedBy, bill.UpdatedBy)
	c.JSON(http.StatusOK, creditBillDetailResponse{
		GetCreditBillByIDRow: bill,
		CreatedByName:        createdByName,
		UpdatedByName:        updatedByName,
	})
}

func langBuilder(arabic bool) *invoice.Builder {
	b := invoice.NewBuilder()
	if arabic {
		b.WithArabic()
	} else {
		b.WithEnglish()
	}
	return b
}

func b2cInvoice(arabic bool, paper models.PaperSize, bill model.Bill, products []model.BillProductResponse) *invoice.Builder {
	var qrCode string = ""
	if bill.QRCode != nil {
		qrCode = *bill.QRCode
	}

	bill.Address = "ﺍﻟﻤﺒﺮﺯ, ﺣﻲ ﺍﻟﺮﺍﺷﺪﻳﺔ ﺍﻟﺜﺎﻟﺚ, Abdullah Ibn Muaeqil"

	b := langBuilder(arabic).
		WithDate(bill.EffectiveDate.Local()).
		WithDateFormat("2006-01-02 15:04").
		WithPaper(paper).
		WithTitle("فاتورة ضريبية مبسطة").
		WithInvoiceNumber("INV-"+fmt.Sprint(*bill.SequenceNumber)).
		WithSeller(bill.CompanyName, bill.Address, bill.VatRegistration, bill.CommercialRegistrationNumber).
		WithVATPercentage("15.0").
		WithQRCode(qrCode).
		WithTotals(bill.Discount, bill.TotalBeforeVAT, bill.TotalVAT, bill.Total).
		WithStoreAddress(bill.Address).
		WithStoreName(bill.StoreName)

	if bill.UserName != nil {
		b.WithBuyer(*bill.UserName+" ", "", "", "")
	}

	for _, p := range products {
		b.AddProduct(p.Name+" "+p.PartName, p.Quantity, p.Price, p.Discount, p.TotalVAT, p.Total)
	}

	return b
}

func b2bInvoice(arabic bool, paper models.PaperSize, bill model.Bill, products []model.BillProductResponse, client db.Client) *invoice.Builder {
	address := ""
	commercialRegistration := ""
	if client.Address != nil {
		address = *client.Address
	}
	if client.CommercialRegistration != nil {
		commercialRegistration = *client.CommercialRegistration
	}
	name := client.Name
	if client.CompanyName != nil {
		name = *client.CompanyName
	}

	return b2cInvoice(arabic, paper, bill, products).
		WithBuyer(name, address, client.VatNumber, commercialRegistration)

}

func (h *handler) getProducts(billId uint64) []model.ProductDetails {
	rows, err := h.queries.GetBillProductsWithArticle(context.Background(), billId)
	if err != nil {
		log.Printf("getBillProducts: %v", err)
		return nil
	}
	products := make([]model.ProductDetails, 0, len(rows))
	for _, r := range rows {
		p := model.ProductDetails{
			Price:    r.Price.String(),
			Quantity: r.Quantity.IntPart(),
		}
		if r.ProductID != nil {
			p.Id = int(*r.ProductID)
		}
		if r.ArticleID.Valid {
			p.ArticleId = int(r.ArticleID.Int64)
		}
		if r.Articlenumber != nil {
			p.ArticleNumber = *r.Articlenumber
		}
		if r.Genericarticledescription != nil {
			p.Description = *r.Genericarticledescription
		}
		products = append(products, p)
	}
	return products
}

func (h *handler) DeleteBillDetail(c *gin.Context) {

	idStr := c.Param("id")
	billID, err := parseBillID(idStr)
	if err != nil {
		c.AbortWithError(http.StatusBadRequest, err)
		return
	}
	if !h.checkBillIDAccess(c, billID) {
		return
	}

	userSession := GetSessionInfo(c)
	ctx := handlerAuditContext(c)
	c.Request = c.Request.WithContext(ctx)
	observability.EnrichSpan(ctx,
		attribute.String("erp.doc_type", "bill"),
		attribute.String("erp.doc_id", strconv.FormatUint(billID, 10)),
	)

	tx, err := h.DB.BeginTx(ctx, nil)
	if err != nil {
		c.AbortWithError(http.StatusInternalServerError, err)
		return
	}
	defer tx.Rollback()
	qtx := h.queries.WithTx(tx)

	// Only a draft can be deleted. A final sale is an issued document, and a cancellation is a credit note (B6). The row lock
	// taken here holds the sale until this transaction ends, and the check runs before any stock is put back.
	state, err := qtx.GetBillStateForUpdate(ctx, billID)
	if errors.Is(err, sql.ErrNoRows) {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	if err != nil {
		c.AbortWithError(http.StatusInternalServerError, err)
		return
	}
	if state != 0 {
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{"message": "a final sale cannot be deleted; cancel it with a credit note"})
		return
	}

	// ── Stock tracking: restore stock BEFORE deleting the bill (need bill data intact) ──
	if err := h.reverseSaleMovements(qtx, c, billID, int32(userSession.id)); err != nil {
		log.Printf("DeleteBillDetail: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{
			"detail": err.Error(),
			"type":   "stock_error",
		})
		return
	}

	// Soft-delete the bill
	res, err := qtx.SoftDeleteBill(ctx, db.SoftDeleteBillParams{
		UpdatedBy: actorUserIDPtrOrFallback(ctx, int32(userSession.id)),
		ID:        billID,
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
		EntityType: "bill",
		EntityID:   strconv.FormatUint(billID, 10),
		Action:     "delete",
		OldValues:  map[string]any{"state": state},
		NewValues:  map[string]any{"state": -1},
	}); err != nil {
		log.Printf("DeleteBillDetail audit: %v", err)
		c.AbortWithError(http.StatusInternalServerError, err)
		return
	}

	if err := tx.Commit(); err != nil {
		c.AbortWithError(http.StatusInternalServerError, err)
		return
	}

	c.Status(http.StatusOK)
}
