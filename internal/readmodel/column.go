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
	var result strings.Builder
	runes := []rune(s)

	isUpper := func(r rune) bool { return r >= 'A' && r <= 'Z' }
	isLower := func(r rune) bool { return r >= 'a' && r <= 'z' }
	isDigit := func(r rune) bool { return r >= '0' && r <= '9' }

	for i, r := range runes {
		if i > 0 && isUpper(r) {
			prev := runes[i-1]
			// Split before the last capital of an acronym, as in HTTPServer.
			endsAcronym := isUpper(prev) && i+1 < len(runes) && isLower(runes[i+1])
			if isLower(prev) || isDigit(prev) || endsAcronym {
				result.WriteByte('_')
			}
		}

		result.WriteRune(r)
	}
	return strings.ToLower(result.String())
}
