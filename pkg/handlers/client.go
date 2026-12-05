package handlers

import (
	"database/sql"
	"errors"
	"fmt"
	"ifritah/web-service-gin/pkg/audit"
	db "ifritah/web-service-gin/pkg/db/gen"
	"ifritah/web-service-gin/pkg/model"
	"ifritah/web-service-gin/pkg/pagination"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-sql-driver/mysql"
	"github.com/shopspring/decimal"
)

type clientDetailResponse struct {
	db.Client
	CreatedByName string `json:"created_by_name,omitempty"`
	UpdatedByName string `json:"updated_by_name,omitempty"`
}

func (h *handler) GetClient(c *gin.Context) {
	// user := GetSessionInfo(c)
	id, err := parseUint32Param(c.Param("id"))
	if err != nil {
		c.AbortWithError(http.StatusBadRequest, err)
		return
	}

	res, err := h.queries.GetClientByID(c.Request.Context(), id)
	if err != nil {
		c.AbortWithError(http.StatusInternalServerError, err)
		return
	}

	createdByName, updatedByName := h.resolveActorNames(c.Request.Context(), res.CreatedBy, res.UpdatedBy)
	c.JSON(http.StatusOK, clientDetailResponse{
		Client:        res,
		CreatedByName: createdByName,
		UpdatedByName: updatedByName,
	})

}

const clientListSort = "-updated_at"

// errGetAllClient is the log-prefix format used by every error path
// in GetAllClient (Sonar S1192).
const errGetAllClient = "GetAllClient: %v"

func (h *handler) GetAllClient(c *gin.Context) {
	request := model.PaginationRequest{}

	if err := c.BindJSON(&request); err != nil {
		log.Printf(errGetAllClient, err)
		c.Status(http.StatusBadRequest)
		return
	}

	listReq := listRequestFromPagination(request)
	if err := listReq.Validate(clientListSort); err != nil {
		log.Printf(errGetAllClient, err)
		c.Status(http.StatusBadRequest)
		return
	}

	cur, _ := listReq.DecodedCursor()
	cursorUpdatedAt, cursorID, ok := cursorDateAndID(cur)
	if !ok {
		log.Printf("GetAllClient: malformed cursor")
		c.Status(http.StatusBadRequest)
		return
	}
	var cursorIDPtr *uint32
	if cursorID != nil {
		v := uint32(*cursorID)
		cursorIDPtr = &v
	}

	limit := listReq.EffectiveLimit()

	queryLike, _ := buildLikeAndDigitsExact(request.Query)

	phonePrefix := buildPlainPrefixFilter(request.Phone)
	vatPrefix := buildPlainPrefixFilter(request.VatNumber)
	crPrefix := buildPlainPrefixFilter(request.CommercialRegistration)

	res, err := h.queries.GetClients(c.Request.Context(), db.GetClientsParams{
		QueryLike:       queryLike,
		PhonePrefix:     phonePrefix,
		VatPrefix:       vatPrefix,
		CrPrefix:        crPrefix,
		CursorUpdatedAt: cursorUpdatedAt,
		CursorID:        cursorIDPtr,
		Limit:           int32(limit + 1),
	})
	if err != nil {
		log.Printf(errGetAllClient, err)
		c.AbortWithStatus(http.StatusInternalServerError)
		return
	}

	envelope := pagination.BuildEnvelope(
		res,
		limit,
		clientListSort,
		func(cl db.Client) []any {
			return []any{cl.UpdatedAt.UTC().Format(time.RFC3339Nano), cl.ID}
		},
	)
	c.JSON(http.StatusOK, envelope)
}

type CreateClientRequest struct {
	Name                   string           `json:"name" binding:"required"`
	CompanyName            *string          `json:"company_name" binding:"required"`
	Email                  *string          `json:"email" binding:"required"`
	Phone                  *string          `json:"phone" binding:"required"`
	Address                *string          `json:"address" binding:"required"`
	VatNumber              string           `json:"vat_number" binding:"required"`
	Number                 *string          `json:"number"`
	BankAccount            *string          `json:"bank_account"`
	PreferredPaymentMethod int8             `json:"preferred_payment_method"`
	CreditLimit            *decimal.Decimal `json:"credit_limit"`
	PaymentTermsDays       int32            `json:"payment_terms_days"`
	ShortAddress           *string          `json:"short_address"`
	CommercialRegistration *string          `json:"commercial_registration"`
}

func clientAuditValues(name string, companyName, email, phone, address *string, vatNumber string, number, bankAccount *string, preferredPaymentMethod int8, creditLimit decimal.Decimal, paymentTermsDays int32, shortAddress, commercialRegistration *string) map[string]any {
	return map[string]any{
		"name":                     name,
		"company_name":             companyName,
		"email":                    email,
		"phone":                    phone,
		"address":                  address,
		"vat_number":               vatNumber,
		"number":                   number,
		"bank_account":             bankAccount,
		"preferred_payment_method": preferredPaymentMethod,
		"credit_limit":             creditLimit.StringFixed(2),
		"payment_terms_days":       paymentTermsDays,
		"short_address":            shortAddress,
		"commercial_registration":  commercialRegistration,
	}
}

func (h *handler) CreateClient(c *gin.Context) {

	var request CreateClientRequest
	if err := c.BindJSON(&request); err != nil {
		return
	}

	if request.CreditLimit == nil {
		request.CreditLimit = &decimal.Zero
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

	query := db.CreateClientParams{
		Name:                   request.Name,
		CompanyName:            request.CompanyName,
		Email:                  request.Email,
		Address:                request.Address,
		Phone:                  request.Phone,
		VatNumber:              request.VatNumber,
		Number:                 request.Number,
		BankAccount:            request.BankAccount,
		PreferredPaymentMethod: request.PreferredPaymentMethod,
		CreditLimit:            *request.CreditLimit,
		PaymentTermsDays:       request.PaymentTermsDays,
		ShortAddress:           request.ShortAddress,
		CommercialRegistration: request.CommercialRegistration,
		CreatedBy:              actor,
		UpdatedBy:              actor,
	}

	res, err := qtx.CreateClient(ctx, query)
	if err != nil {
		if IsDuplicate(err) {
			c.JSON(http.StatusBadRequest, fmt.Errorf("Client vat number already exists in this store"))
		} else {
			c.AbortWithError(http.StatusInternalServerError, err)
		}
		return
	}

	clientID, err := res.LastInsertId()
	if err != nil || clientID <= 0 {
		if err != nil {
			log.Printf("CreateClient last insert id: %s", sanitizeForLog(err.Error()))
			c.AbortWithError(http.StatusInternalServerError, err)
			return
		}
		c.AbortWithError(http.StatusInternalServerError, errors.New("CreateClient: missing inserted client ID"))
		return
	}
	if err := audit.Record(ctx, tx, audit.Entry{
		EntityType: "client",
		EntityID:   strconv.FormatInt(clientID, 10),
		Action:     "create",
		NewValues: clientAuditValues(
			request.Name, request.CompanyName, request.Email, request.Phone, request.Address,
			request.VatNumber, request.Number, request.BankAccount, request.PreferredPaymentMethod,
			*request.CreditLimit, request.PaymentTermsDays, request.ShortAddress, request.CommercialRegistration,
		),
	}); err != nil {
		log.Printf("CreateClient audit: %s", sanitizeForLog(err.Error()))
		c.AbortWithError(http.StatusInternalServerError, err)
		return
	}

	if err := tx.Commit(); err != nil {
		c.AbortWithError(http.StatusInternalServerError, err)
		return
	}

	c.Status(http.StatusCreated)
}

func (h *handler) UpdateClient(c *gin.Context) {

	id, err := parseUint32Param(c.Param("id"))
	if err != nil {
		c.AbortWithError(http.StatusBadRequest, err)
		return
	}

	var request CreateClientRequest
	if err := c.BindJSON(&request); err != nil {
		return
	}

	if request.CreditLimit == nil {
		request.CreditLimit = &decimal.Zero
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

	var oldValues map[string]any
	if prev, prevErr := qtx.GetClientByID(ctx, id); prevErr == nil {
		oldValues = clientAuditValues(
			prev.Name, prev.CompanyName, prev.Email, prev.Phone, prev.Address,
			prev.VatNumber, prev.Number, prev.BankAccount, prev.PreferredPaymentMethod,
			prev.CreditLimit, prev.PaymentTermsDays, prev.ShortAddress, prev.CommercialRegistration,
		)
	} else if !errors.Is(prevErr, sql.ErrNoRows) {
		log.Printf("UpdateClient read previous client: %s", sanitizeForLog(prevErr.Error()))
	}

	query := db.UpdateClientParams{
		Name:                   request.Name,
		CompanyName:            request.CompanyName,
		Email:                  request.Email,
		Address:                request.Address,
		Phone:                  request.Phone,
		VatNumber:              request.VatNumber,
		ID:                     id,
		Number:                 request.Number,
		BankAccount:            request.BankAccount,
		PreferredPaymentMethod: request.PreferredPaymentMethod,
		CreditLimit:            *request.CreditLimit,
		PaymentTermsDays:       request.PaymentTermsDays,
		ShortAddress:           request.ShortAddress,
		CommercialRegistration: request.CommercialRegistration,
		UpdatedBy:              actor,
	}
	res, err := qtx.UpdateClient(ctx, query)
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
			EntityType: "client",
			EntityID:   strconv.FormatUint(uint64(id), 10),
			Action:     "update",
			OldValues:  oldValues,
			NewValues: clientAuditValues(
				request.Name, request.CompanyName, request.Email, request.Phone, request.Address,
				request.VatNumber, request.Number, request.BankAccount, request.PreferredPaymentMethod,
				*request.CreditLimit, request.PaymentTermsDays, request.ShortAddress, request.CommercialRegistration,
			),
		}); err != nil {
			log.Printf("UpdateClient audit: %s", sanitizeForLog(err.Error()))
			c.AbortWithError(http.StatusInternalServerError, err)
			return
		}
	}

	if err := tx.Commit(); err != nil {
		c.AbortWithError(http.StatusInternalServerError, err)
		return
	}

	c.Status(http.StatusCreated)
}

func (h *handler) DeleteClient(c *gin.Context) {
	// user := GetSessionInfo(c)
	id, err := parseUint32Param(c.Param("id"))
	if err != nil {
		c.AbortWithError(http.StatusBadRequest, err)
		return
	}

	ctx := handlerAuditContext(c)
	c.Request = c.Request.WithContext(ctx)

	tx, err := h.DB.BeginTx(ctx, nil)
	if err != nil {
		c.AbortWithError(http.StatusInternalServerError, err)
		return
	}
	defer tx.Rollback()
	qtx := h.queries.WithTx(tx)

	res, err := qtx.DeleteClient(ctx, db.DeleteClientParams{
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
			EntityType: "client",
			EntityID:   strconv.FormatUint(uint64(id), 10),
			Action:     "delete",
			OldValues:  map[string]any{"is_deleted": false},
			NewValues:  map[string]any{"is_deleted": true},
		}); err != nil {
			log.Printf("DeleteClient audit: %s", sanitizeForLog(err.Error()))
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

func IsDuplicate(err error) bool {
	var mysqlErr *mysql.MySQLError
	return errors.As(err, &mysqlErr) && mysqlErr.Number == 1062
}
