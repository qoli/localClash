package chatgptavailable

import (
	"time"
)

type Candidate struct {
	Name        string
	Fingerprint string
	Proxy       map[string]any
}

type Observation struct {
	Fingerprint          string              `json:"fingerprint"`
	Available            bool                `json:"available"`
	ServiceRejected      bool                `json:"service_rejected,omitempty"`
	Duration             time.Duration       `json:"-"`
	OAuthAttempts        int                 `json:"oauth_attempts"`
	OAuthAdmissionStatus string              `json:"oauth_admission_status,omitempty"`
	OAuthHTTPStatus      int                 `json:"oauth_http_status,omitempty"`
	OAuthErrorCode       string              `json:"oauth_error_code,omitempty"`
	OAuthResponseBytes   int64               `json:"oauth_response_bytes,omitempty"`
	OAuthError           string              `json:"oauth_error,omitempty"`
	StatsigAttempts      int                 `json:"statsig_attempts"`
	StatsigStatus        string              `json:"statsig_status,omitempty"`
	StatsigHTTPStatus    int                 `json:"statsig_http_status,omitempty"`
	StatsigErrorCode     string              `json:"statsig_error_code,omitempty"`
	StatsigCountry       string              `json:"statsig_country,omitempty"`
	ContentEncoding      string              `json:"content_encoding,omitempty"`
	CompressedBytes      int64               `json:"compressed_bytes,omitempty"`
	DecompressedBytes    int64               `json:"decompressed_bytes,omitempty"`
	StatsigError         string              `json:"statsig_error,omitempty"`
	IPVerification       *IPVerification     `json:"ip_verification,omitempty"`
	Streaming            *streamVerification `json:"streaming,omitempty"`
}

func stringValue(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	return ""
}
