package helpers

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/go-playground/validator/v10"
	"github.com/moogar0880/problems"
)

var (
	// ErrEncryptedPDF is returned when the input pdf is encrypted
	ErrEncryptedPDF = NewError("encrypted_pdf")
	// ErrInvalidPDF is returned when the input is not a readable pdf
	ErrInvalidPDF = NewError("invalid_pdf")
	// ErrNotBase64 is returned when the input is not base64 encoded
	ErrNotBase64 = NewError("not_base64")
	// ErrNoInfoDictionary is returned when the pdf has no document information dictionary
	ErrNoInfoDictionary = NewError("no_info_dictionary")
	// ErrAlreadySigned is returned when the input pdf already holds a signature
	ErrAlreadySigned = NewError("already_signed")
	// ErrUnsupportedPDF is returned when the pdf holds content that the sealer cannot update safely
	ErrUnsupportedPDF = NewError("unsupported_pdf")
	// ErrSealFailed is returned when signing a pdf fails
	ErrSealFailed = NewError("seal_failed")

	// ErrNoRootCertificates is returned when no trust root can be loaded
	ErrNoRootCertificates = NewError("no_root_certificates")
	// ErrInvalidCertificate is returned when a file is neither a PEM nor a DER certificate
	ErrInvalidCertificate = NewError("invalid_certificate")
	// ErrInvalidRootCA is returned when a root CA file holds no certificate
	ErrInvalidRootCA = NewError("invalid_root_ca")
	// ErrNoCertificateLoaded is returned when a certificate reloader has no certificate
	ErrNoCertificateLoaded = NewError("no_certificate_loaded")

	// ErrConfigIsFolder is returned when the config path is a folder
	ErrConfigIsFolder = NewError("config_is_folder")
	// ErrUnknownService is returned when a configuration is requested for an unknown service
	ErrUnknownService = NewError("unknown_service")
	// ErrUnsupportedKVType is returned for an unknown kv backend
	ErrUnsupportedKVType = NewError("unsupported_kv_type")

	// ErrPKCS11ModulePath is returned when the pkcs11 module path is not absolute
	ErrPKCS11ModulePath = NewError("pkcs11_module_path_not_absolute")
	// ErrPKCS11NotFound is returned when the pkcs11 slot or token is missing
	ErrPKCS11NotFound = NewError("pkcs11_slot_or_token_not_found")
	// ErrPKCS11NotOpen is returned when the pkcs11 session is closed
	ErrPKCS11NotOpen = NewError("pkcs11_session_not_open")
	// ErrPKCS11Unsupported is returned for an unsupported key type, hash or mode
	ErrPKCS11Unsupported = NewError("pkcs11_unsupported")
	// ErrPKCS11BadSignature is returned when the token returns a malformed signature
	ErrPKCS11BadSignature = NewError("pkcs11_bad_signature")

	// ErrDocumentIsRevoked is returned when a document is revoked
	ErrDocumentIsRevoked = NewError("document_is_revoked")
	// ErrNoTransactionID is returned when transactionID is not present
	ErrNoTransactionID = NewError("no_transaction_id")

	// ErrNoDocumentFound is returned when no document is found
	ErrNoDocumentFound = NewError("no_document_found")

	// ErrNoDocumentData is returned when no document_data is found
	ErrNoDocumentData = NewError("no_document_data")

	// ErrEmptyPDF is returned when the PDF is empty
	ErrEmptyPDF = NewError("empty_pdf")
)

// inputErrors are the errors that mean the pdf itself cannot be sealed, so a retry cannot help.
var inputErrors = []*Error{
	ErrNotBase64,
	ErrInvalidPDF,
	ErrEncryptedPDF,
	ErrNoInfoDictionary,
	ErrAlreadySigned,
	ErrUnsupportedPDF,
}

// InputError returns the input error that err wraps, or nil when the cause is not the pdf itself.
func InputError(err error) *Error {
	for _, inputErr := range inputErrors {
		if errors.Is(err, inputErr) {
			return inputErr
		}
	}

	return nil
}

type Error struct {
	Title   string `json:"title" `
	Details any    `json:"details" xml:"details"`
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	if e.Details == nil {
		return fmt.Sprintf("Error: [%s]", e.Title)
	}
	return fmt.Sprintf("Error: [%s] %+v", e.Title, e.Details)
}

type ErrorResponse struct {
	Error *Error `json:"error"`
}

func NewError(id string) *Error {
	return &Error{Title: id}
}

func NewErrorDetails(id string, details any) *Error {
	return &Error{Title: id, Details: details}
}

// NewErrorFromError creates a new Error from an error
func NewErrorFromError(err error) *Error {
	if err == nil {
		return nil
	}
	if pbErr, ok := err.(*Error); ok {
		return pbErr
	}
	if jsonUnmarshalTypeError, ok := err.(*json.UnmarshalTypeError); ok {
		return &Error{Title: "json_type_error", Details: formatJSONUnmarshalTypeError(jsonUnmarshalTypeError)}
	}
	if jsonSyntaxError, ok := err.(*json.SyntaxError); ok {
		return &Error{Title: "json_syntax_error", Details: map[string]any{"position": jsonSyntaxError.Offset, "error": jsonSyntaxError.Error()}}
	}
	if validatorErr, ok := err.(validator.ValidationErrors); ok {
		return &Error{Title: "validation_error", Details: formatValidationErrors(validatorErr)}
	}

	return NewErrorDetails("internal_server_error", err.Error())
}

func formatValidationErrors(err validator.ValidationErrors) []map[string]any {
	v := make([]map[string]any, 0)
	for _, e := range err {
		splits := strings.SplitN(e.Namespace(), ".", 2)
		v = append(v, map[string]any{
			"field":           e.Field(),
			"namespace":       splits[1],
			"type":            e.Kind().String(),
			"validation":      e.Tag(),
			"validationParam": e.Param(),
			"value":           e.Value(),
		})
	}
	return v
}

func formatJSONUnmarshalTypeError(err *json.UnmarshalTypeError) []map[string]any {
	return []map[string]any{
		{
			"field":    err.Field,
			"expected": err.Type.Kind().String(),
			"actual":   err.Value,
		},
	}
}

func Problem404() *problems.Problem {
	problem := problems.NewStatusProblem(404)

	return problem
}
