package model

import (
	"database/sql"
	db "ifritah/web-service-gin/pkg/db/gen"
	"time"

	"github.com/shopspring/decimal"
)

type BillBase struct {
	Id             int           `json:"id"`
	EffectiveDate  sql.NullTime  `json:"effective_date"`
	PaymentDueDate *sql.NullTime `json:"payment_due_date"`
	State          int           `json:"state"`
	SubTotal       float64       `json:"subtotal"`
	Total          float64       `json:"total"`
	TotalVAT       float64       `json:"total_vat"`
	TotalBeforeVAT float64       `json:"total_before_vat"`
	Discount       float64       `json:"discount"`
	Vat            float64       `json:"vat"`
	SequenceNumber int           `json:"sequence_number"`
	Type           bool          `json:"type"`
	CreditState    *int          `json:"credit_state"`
}

type BillRequestFilter struct {
	StoreIds  []int      `json:"store_ids"`
	StartDate *time.Time `json:"start_date"`
	EndDate   *time.Time `json:"end_date"`
	// Cursor pagination (preferred). Empty Cursor + zero Limit falls
	// back to the legacy Page/PageSize keys for one release.
	Limit  int    `json:"limit"`
	Cursor string `json:"cursor"`
	Sort   string `json:"sort"`
	Dir    string `json:"dir"`
	// Legacy offset paging — accepted but ignored once Cursor is set.
	Page     int     `json:"page_number"`
	PageSize int     `json:"page_size"`
	Query    *string `json:"query"`
	// State filter. nil or -1 = "any non-deleted"; else exact match.
	State *int32 `json:"state"`

	// Typed-field prefix filters; empty/missing = no-op.
	Phone                  *string `json:"phone"`
	SequenceNumber         *string `json:"sequence_number"`
	SupplierSequenceNumber *string `json:"supplier_sequence_number"`
}

type AddBillRequest struct {
	StoreId         int32           `json:"store_id" binding:"required"`
	State           int32           `json:"state"`
	EffectiveDate   *time.Time      `json:"effective_date"`
	PaymentDueDate  *time.Time      `json:"payment_due_date"`
	PaymentDate     *time.Time      `json:"payment_date"`
	Discount        decimal.Decimal `json:"discount" binding:"required"`
	PaidAmount      decimal.Decimal `json:"paid_amount" `
	MaintenanceCost decimal.Decimal `json:"maintenance_cost" binding:"required"`
	UserName        *string         `json:"user_name"`
	UserPhoneNumber *string         `json:"user_phone_number"`
	Note            *string         `json:"note"`
	Products        []BillProduct   `json:"products" binding:"required,dive"`
	ManualProducts  []BillProduct   `json:"manual_products" binding:"required,dive"`
	ClientID        *int32          `json:"client_id" `
	PaymentMethod   int32           `json:"payment_method" binding:"required"`
	BranchID        uint32          `json:"branch_id" binding:"required"`
	DeliverDate     *time.Time      `json:"deliver_date"`
	PosID           string          `json:"pos_id"`
	BillRequestID   string          `json:"bill_request_id"`
}

type BillProduct struct {
	ProductId *uint64         `json:"product_id"`
	Name      string          `json:"name"`
	PartName  string          `json:"part_name"` // ← add this
	Price     decimal.Decimal `json:"price" binding:"required"`
	Quantity  decimal.Decimal `json:"quantity" binding:"required"`
	Discount  decimal.Decimal `json:"discount" binding:"required"`
}

type BillProductResponse struct {
	ProductId      *int32 `json:"product_id" binding:"required"`
	Name           string `json:"name"`
	Price          string `json:"price" binding:"required"`
	Discount       string `json:"discount"`
	Quantity       string `json:"quantity" binding:"required"`
	TotalBeforeVAT string `json:"total_before_vat"`
	TotalVAT       string `json:"total_vat"`
	Total          string `json:"total"`
	PartName       string `json:"part_name"`
	Type           int8
}

type AddProductToBillParams struct {
	ProductID *int32 `json:"product_id"`
	Price     string `json:"price"`
	Quantity  string `json:"quantity"`
	BillID    int32  `json:"bill_id"`
}

type TempManualProduct struct {
	PartName string `json:"part_name" binding:"required"`
	Price    string `json:"price" binding:"required"`
	Quantity string `json:"quantity" binding:"required"`
}

type ProductDetails struct {
	Id            int    `json:"id" binding:"required"`
	Price         string `json:"price" binding:"required"`
	Quantity      int64  `json:"quantity" binding:"required"`
	ArticleId     int    `json:"article_id"`
	ArticleNumber string `json:"article_number"`
	Description   string `json:"description"`
}

type Bill struct {
	Id                           uint64                `json:"id"`
	EffectiveDate                time.Time             `json:"effective_date"`
	PaymentDueDate               *time.Time            `json:"payment_due_date"`
	State                        int32                 `json:"state"`
	Discount                     string                `json:"discount"`
	VatRegistration              string                `json:"vat_registration"`
	Address                      string                `json:"address"`
	StoreName                    string                `json:"store_name"`
	CompanyName                  string                `json:"company_name"`
	SequenceNumber               *uint64               `json:"sequence_number"`
	Type                         bool                  `json:"type"`
	StoreId                      int32                 `json:"store_id"`
	MerchantId                   int32                 `json:"merchant_id"`
	MaintenanceCost              string                `json:"maintenance_cost"`
	Note                         *string               `json:"note"`
	UserName                     *string               `json:"user_name"`
	UserPhoneNumber              *string               `json:"user_phone_number"`
	Products                     []BillProductResponse `json:"products"`
	ManualProducts               []BillProductResponse `json:"manual_products"`
	CreditState                  *int32                `json:"credit_state"`
	CreditNote                   *string               `json:"credit_note"`
	QRCode                       *string               `json:"qr_code"`
	TotalBeforeVAT               string                `json:"total_before_vat"`
	TotalVAT                     string                `json:"total_vat"`
	Total                        string                `json:"total"`
	Client                       *db.Client            `json:"client"`
	ClientID                     *int32                `json:"client_id"`
	PaymentMethod                int32                 `json:"payment_method"`
	BranchID                     *uint32               `json:"branch_id"`
	DeliverDate                  *time.Time            `json:"deliver_date"`
	CreatedBy                    *int32                `json:"created_by"`
	UpdatedBy                    *int32                `json:"updated_by"`
	CreatedByName                string                `json:"created_by_name,omitempty"`
	UpdatedByName                string                `json:"updated_by_name,omitempty"`
	CreatedAt                    time.Time             `json:"created_at"`
	UpdatedAt                    time.Time             `json:"updated_at"`
	CreditID                     *uint64               `json:"credit_note_id,omitempty"`
	CommercialRegistrationNumber string
}
