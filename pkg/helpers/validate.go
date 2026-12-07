package helpers

import (
	"reflect"
	"strings"

	"github.com/go-playground/validator/v10"
)

// NewValidator creates a validator that reports field names as their json tag.
func NewValidator() *validator.Validate {
	validate := validator.New()

	validate.RegisterTagNameFunc(func(field reflect.StructField) string {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")

		if name == "-" {
			return ""
		}

		return name
	})

	return validate
}

// Check validates a struct and returns the failure as an *Error.
func Check(s any) error {
	if err := NewValidator().Struct(s); err != nil {
		return NewErrorFromError(err)
	}

	return nil
}
