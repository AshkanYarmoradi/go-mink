// Package readmodel provides shared struct-to-column mapping for read models.
package readmodel

import (
	"reflect"
	"strings"
)

// ColumnName returns the mapped column and whether the field is excluded.
func ColumnName(field reflect.StructField) (name string, skip bool) {
	tag := field.Tag.Get("mink")
	if tag == "-" {
		return "", true
	}
	if name, _, _ := strings.Cut(tag, ","); name != "" {
		return name, false
	}
	return SnakeCase(field.Name), false
}

// SnakeCase converts CamelCase to snake_case.
// It handles acronyms like ID, HTTP, URL correctly:
//   - "OrderID" -> "order_id"
//   - "HTTPServer" -> "http_server"
//   - "CustomerID" -> "customer_id"
func SnakeCase(s string) string {
	if s == "" {
		return ""
	}

	var result strings.Builder
	runes := []rune(s)

	isUpper := func(r rune) bool { return r >= 'A' && r <= 'Z' }
	isLower := func(r rune) bool { return r >= 'a' && r <= 'z' }
	isDigit := func(r rune) bool { return r >= '0' && r <= '9' }

	for i, r := range runes {
		if i > 0 && isUpper(r) {
			prev := runes[i-1]
			var next rune
			if i+1 < len(runes) {
				next = runes[i+1]
			}

			// Insert underscore in two cases:
			// 1) Transition from lower/digit to upper: "orderID" -> "order_id"
			// 2) End of acronym before lower: "HTTPServer" -> "http_server"
			if isLower(prev) || isDigit(prev) ||
				(isUpper(prev) && next != 0 && isLower(next)) {
				result.WriteByte('_')
			}
		}

		result.WriteRune(r)
	}
	return strings.ToLower(result.String())
}
