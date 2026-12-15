package model

// SealRequest is published by apigw on the seal queue.
type SealRequest struct {
	TransactionID string `json:"transaction_id,omitempty"`
	Data          string `json:"data,omitempty"`
}

// SealReply is published by a sealer on the cache queue.
type SealReply struct {
	TransactionID string `json:"transaction_id,omitempty"`
	Data          string `json:"data,omitempty"`
	Error         string `json:"error,omitempty"`
	SealerBackend string `json:"sealer_backend,omitempty"`
}
