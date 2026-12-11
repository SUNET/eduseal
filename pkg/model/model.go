package model

// Document is the general document type.
// Error is set instead of Data when the sealer rejected the document. It is the title of a helpers.Error.
type Document struct {
	TransactionID string `json:"transaction_id" bson:"transaction_id"`
	Data          string `json:"data" bson:"base64_data"`
	SealerBackend string `json:"sealer_backend" bson:"sealer_backend"`
	Error         string `json:"error,omitempty" bson:"error"`
	Message       string `json:"message,omitempty" bson:"message"`
	RevokedAt     int64  `json:"revoked_at,omitempty" bson:"revoked_at"`
	Reason        string `json:"reason,omitempty" bson:"reason"`
}
