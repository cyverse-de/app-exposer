package v1

// ImageCacheRequest is the request body for bulk image cache operations.
type ImageCacheRequest struct {
	Images []string `json:"images"`
}

// ImageCacheResult reports the outcome of a single image cache operation.
type ImageCacheResult struct {
	Image  string `json:"image"`
	Status string `json:"status"`          // "ok" or "error"
	Error  string `json:"error,omitempty"` // present only when status is "error"
}

// ImageCacheBulkResponse is the response body for bulk image cache operations.
type ImageCacheBulkResponse struct {
	Results []ImageCacheResult `json:"results"`
}

// ImageCacheStatus describes the cache state of a single image.
type ImageCacheStatus struct {
	Image   string `json:"image"`
	ID      string `json:"id"`
	Ready   int32  `json:"ready"`
	Desired int32  `json:"desired"`
	Status  string `json:"status"` // "ready", "pulling", "cached-with-errors", "error"
}

// ImageCacheListResponse is the response body for listing cached images.
type ImageCacheListResponse struct {
	Images []ImageCacheStatus `json:"images"`
}
