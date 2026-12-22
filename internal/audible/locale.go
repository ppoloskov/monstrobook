package audible

import (
	"fmt"
	"strings"
)

// Marketplace is one Audible/Amazon storefront.
type Marketplace struct {
	Code          string `json:"code"`
	Domain        string `json:"domain"`
	MarketplaceID string `json:"marketplaceId"`
}

var marketplaces = map[string]Marketplace{
	"us": {Code: "us", Domain: "com", MarketplaceID: "AF2M0KC94RCEA"},
	"uk": {Code: "uk", Domain: "co.uk", MarketplaceID: "A2I9A3Q2GNFNGQ"},
	"de": {Code: "de", Domain: "de", MarketplaceID: "AN7V1F1VY261K"},
	"fr": {Code: "fr", Domain: "fr", MarketplaceID: "A2728XDNODOQ8T"},
	"ca": {Code: "ca", Domain: "ca", MarketplaceID: "A2CQZ5RBY40XE"},
	"au": {Code: "au", Domain: "com.au", MarketplaceID: "AN7EY7DTAW63G"},
	"jp": {Code: "jp", Domain: "co.jp", MarketplaceID: "A1QAP3MOU4173J"},
	"in": {Code: "in", Domain: "in", MarketplaceID: "AJO3FBRUE6J4S"},
	"it": {Code: "it", Domain: "it", MarketplaceID: "A2N7FU2W2BU2ZC"},
	"es": {Code: "es", Domain: "es", MarketplaceID: "ALMIKO4SZCSAR"},
	"br": {Code: "br", Domain: "com.br", MarketplaceID: "A10J1VAYUDTYRN"},
}

// Marketplaces lists the supported storefronts in a stable order.
func Marketplaces() []Marketplace {
	order := []string{"us", "uk", "de", "fr", "ca", "au", "jp", "in", "it", "es", "br"}
	out := make([]Marketplace, 0, len(order))
	for _, code := range order {
		out = append(out, marketplaces[code])
	}
	return out
}

func lookupMarketplace(code string) (Marketplace, error) {
	m, ok := marketplaces[strings.ToLower(strings.TrimSpace(code))]
	if !ok {
		return Marketplace{}, fmt.Errorf("unsupported Audible marketplace %q", code)
	}
	return m, nil
}
