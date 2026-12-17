package mappingreader

import (
	mappingdomain "github.com/dujiao-next/internal/modules/catalog/mapping/domain"
	procurementcontract "github.com/dujiao-next/internal/modules/procurement/contract"
)

type ProductSource interface {
	GetByLocalProductID(productID uint) (*mappingdomain.Mapping, error)
}

type SKUReaderSource interface {
	GetByLocalSKUID(skuID uint) (*mappingdomain.SKUMapping, error)
}

type ProductReader struct{ source ProductSource }
type SKUReader struct{ source SKUReaderSource }

var _ procurementcontract.ProductMappingReader = (*ProductReader)(nil)
var _ procurementcontract.SKUMappingReader = (*SKUReader)(nil)

func NewProducts(source ProductSource) *ProductReader { return &ProductReader{source: source} }
func NewSKUs(source SKUReaderSource) *SKUReader       { return &SKUReader{source: source} }

func (r *ProductReader) FindConnectionID(productID uint) (uint, bool, error) {
	mapping, err := r.source.GetByLocalProductID(productID)
	if err != nil || mapping == nil {
		return 0, false, err
	}
	return mapping.ConnectionID, true, nil
}

// Synced price is for a preview only. It is not a payment authorization.
func (r *SKUReader) TopupUnitPrice(skuID, upstreamID uint) string {
	m, err := r.source.GetByLocalSKUID(skuID)
	if err != nil || m == nil || m.UpstreamSKUID != upstreamID || !m.UpstreamIsActive {
		return ""
	}
	return m.UpstreamPrice.StringFixed(2)
}

func (r *SKUReader) FindUpstreamSKUID(skuID uint) (uint, bool, error) {
	mapping, err := r.source.GetByLocalSKUID(skuID)
	if err != nil || mapping == nil {
		return 0, false, err
	}
	return mapping.UpstreamSKUID, true, nil
}
