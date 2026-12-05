package model

import (
	db "ifritah/web-service-gin/pkg/db/gen"
	"time"

	"github.com/shopspring/decimal"
)

type PurchaseBill struct {
	Id                     uint64                   `json:"id"`
	EffectiveDate          time.Time                `json:"effective_date"`
	PaymentDueDate         *time.Time               `json:"payment_due_date"`
	State                  int32                    `json:"state"`
	Discount               string                   `json:"discount"`
	SupplierId             int32                    `json:"supplier_id"`
	SupplierSequenceNumber *uint64                  `json:"supplier_sequence_number"`
	StoreId                int32                    `json:"store_id"`
	MerchantId             int                      `json:"merchant_id"`
	Products               []db.PurchaseBillProduct `json:"products"`
	ManualProducts         []db.PurchaseBillProduct `json:"manual_products"`
	TotalBeforeVAT         string                   `json:"total_before_vat"`
	TotalVAT               string                   `json:"total_vat"`
	Total                  string                   `json:"total"`
	Attachments            []string                 `json:"attachments" binding:"required"`
	PDFLink                *string                  `json:"pdf_link"`
	CreatedBy              *int32                   `json:"created_by"`
	UpdatedBy              *int32                   `json:"updated_by"`
	CreatedByName          string                   `json:"created_by_name,omitempty"`
	UpdatedByName          string                   `json:"updated_by_name,omitempty"`
	CreatedAt              time.Time                `json:"created_at"`
	UpdatedAt              time.Time                `json:"updated_at"`
}
type AddPurchaseBillRequest struct {
	StoreId                int32                 `json:"store_id" binding:"required"`
	State                  int32                 `json:"state"`
	EffectiveDate          *time.Time            `json:"effective_date"`
	PaymentDueDate         *time.Time            `json:"payment_due_date"`
	PaymentDate            *time.Time            `json:"payment_date"`
	Discount               decimal.Decimal       `json:"discount"`
	PaidAmount             decimal.Decimal       `json:"paid_amount" `
	Products               []PurchaseBillProduct `json:"products" binding:"required,dive"`
	ManualProducts         []PurchaseBillProduct `json:"manual_products" binding:"required,dive"`
	SupplierId             int32                 `json:"supplier_id" binding:"required"`
	SupplierSequenceNumber uint64                `json:"supplier_sequence_number" binding:"required"`
	Attachments            []string              `json:"attachments"`
	PDFLink                *string               `json:"pdf_link"`
	PaymentMethod          int32                 `json:"payment_method" binding:"required"`
	DeliverDate            *time.Time            `json:"deliver_date"`
}

type PurchaseBillDuplicateCheckRequest struct {
	SupplierId             int32  `json:"supplier_id" binding:"required"`
	SupplierSequenceNumber uint64 `json:"supplier_sequence_number" binding:"required"`
}

type PurchaseBillDuplicateCheckResponse struct {
	Exists         bool    `json:"exists"`
	PurchaseBillId *uint64 `json:"purchase_bill_id,omitempty"`
}

type UploadFileResponse struct {
	FileKey      string `json:"file_key"`
	OriginalName string `json:"original_name"`
	FileSize     int64  `json:"file_size"`
	MimeType     string `json:"mime_type"`
	DownloadURL  string `json:"download_url"`
}

type PurchaseBillProduct struct {
	ProductId   *int32          `json:"product_id"`
	Price       decimal.Decimal `json:"price" binding:"required"`
	Name        string          `json:"name" binding:"required"`
	CostPrice   decimal.Decimal `json:"cost_price" binding:"required"`
	ShelfNumber *string         `json:"shelf_number"`
	Quantity    decimal.Decimal `json:"quantity" binding:"required"`
	TrackStock  bool            `json:"track_stock"`
	// SellingPrice is an optional catalog selling-price override for
	// TrackStock lines. Only admin/manager submissions may use it — see
	// resolveInventorySellingPrice in purchase_bill.go. Employees never get
	// to set this directly; their new products fall back to the store's
	// default_markup_percentage setting applied to CostPrice.
	SellingPrice *decimal.Decimal `json:"selling_price"`
}
