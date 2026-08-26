package reversehttps

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"
)

const (
	protocolVersion = 1

	connectPath  = "/v1/connect"
	pollPath     = "/v1/poll"
	completePath = "/v1/complete"

	maxProtocolJSONBytes = 2 << 20
	maxPayloadBytes      = 1 << 20
	maxHeaderBytes       = 32 << 10
	maxHeaderNames       = 64
	maxHeaderValues      = 16
	maxHeaderNameBytes   = 128
	maxHeaderValueBytes  = 8 << 10
	maxOpaqueIDBytes     = 256
	maxRememberedIDs     = 65536

	minPollTimeout  = time.Second
	maxPollTimeout  = 60 * time.Second
	maxLocalTimeout = 2 * time.Hour
)

type connectRequest struct {
	ProtocolVersion int      `json:"protocol_version"`
	DeviceID        string   `json:"device_id"`
	SlotID          string   `json:"slot_id"`
	Runtime         Runtime  `json:"runtime"`
	MaxConcurrency  int      `json:"max_concurrency"`
	AllowedPaths    []string `json:"allowed_paths"`
}

type connectResponse struct {
	SessionID     string `json:"session_id"`
	Generation    int64  `json:"generation"`
	PollTimeoutMS int64  `json:"poll_timeout_ms"`
}

func (response connectResponse) validate(previousGeneration int64) error {
	if err := validateOpaqueID(response.SessionID); err != nil {
		return errors.New("connect response contains an invalid session identifier")
	}
	if response.Generation <= 0 || response.Generation <= previousGeneration {
		return errors.New("connect response generation does not advance fencing")
	}
	minTimeoutMS := minPollTimeout.Milliseconds()
	maxTimeoutMS := maxPollTimeout.Milliseconds()
	if response.PollTimeoutMS < minTimeoutMS || response.PollTimeoutMS > maxTimeoutMS {
		return errors.New("connect response contains an invalid poll timeout")
	}
	return nil
}

type pollRequest struct {
	SessionID  string `json:"session_id"`
	Generation int64  `json:"generation"`
}

type pollFrame struct {
	Type              string      `json:"type"`
	RequestID         string      `json:"request_id"`
	Method            string      `json:"method,omitempty"`
	Path              string      `json:"path,omitempty"`
	Headers           http.Header `json:"headers,omitempty"`
	Body              []byte      `json:"body,omitempty"`
	DeadlineUnixMilli int64       `json:"deadline_unix_milli,omitempty"`
}

type completeRequest struct {
	SessionID  string      `json:"session_id"`
	Generation int64       `json:"generation"`
	RequestID  string      `json:"request_id"`
	StatusCode int         `json:"status_code"`
	Headers    http.Header `json:"headers"`
	Body       []byte      `json:"body"`
}

func encodeJSON(value any) ([]byte, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, errors.New("protocol request cannot be encoded")
	}
	if len(encoded) > maxProtocolJSONBytes {
		return nil, errors.New("protocol request exceeds the size limit")
	}
	return encoded, nil
}

func decodeJSON(response *http.Response, destination any) error {
	mediaType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return errors.New("protocol response must use application/json")
	}
	contents, err := io.ReadAll(io.LimitReader(response.Body, maxProtocolJSONBytes+1))
	if err != nil {
		return errors.New("protocol response cannot be read")
	}
	if len(contents) > maxProtocolJSONBytes {
		return errors.New("protocol response exceeds the size limit")
	}
	decoder := json.NewDecoder(bytes.NewReader(contents))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return errors.New("protocol response contains invalid JSON")
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return errors.New("protocol response contains trailing data")
	}
	return nil
}

func validateOpaqueID(identifier string) error {
	if len(identifier) == 0 || len(identifier) > maxOpaqueIDBytes {
		return errors.New("opaque identifier has an invalid length")
	}
	for _, character := range identifier {
		if character < 0x21 || character > 0x7e {
			return errors.New("opaque identifier must contain visible ASCII characters")
		}
	}
	return nil
}

func validateRequestHeaders(headers http.Header) (http.Header, error) {
	return validateHeaders(headers, map[string]struct{}{
		"Accept":           {},
		"Content-Type":     {},
		"X-A2a-Extensions": {},
	})
}

func validateResponseHeaders(headers http.Header) (http.Header, error) {
	return validateHeaders(headers, map[string]struct{}{
		"Cache-Control":    {},
		"Content-Type":     {},
		"Etag":             {},
		"Last-Modified":    {},
		"X-A2a-Extensions": {},
	})
}

func validateHeaders(headers http.Header, allowed map[string]struct{}) (http.Header, error) {
	if len(headers) > maxHeaderNames {
		return nil, errors.New("header count exceeds the limit")
	}
	result := make(http.Header, len(headers))
	total := 0
	for name, values := range headers {
		canonical := http.CanonicalHeaderKey(name)
		if canonical == "" || !validHeaderName(name) || len(name) > maxHeaderNameBytes {
			return nil, errors.New("header name is invalid")
		}
		if _, exists := result[canonical]; exists {
			return nil, errors.New("header names are ambiguous")
		}
		if forbiddenHeader(canonical) {
			return nil, fmt.Errorf("header %s is not permitted", canonical)
		}
		if _, permitted := allowed[canonical]; !permitted {
			return nil, fmt.Errorf("header %s is not allowlisted", canonical)
		}
		if len(values) > maxHeaderValues {
			return nil, errors.New("header value count exceeds the limit")
		}
		total += len(canonical)
		copied := make([]string, len(values))
		for index, value := range values {
			if len(value) > maxHeaderValueBytes || strings.ContainsAny(value, "\r\n\x00") {
				return nil, errors.New("header value is invalid")
			}
			total += len(value)
			if total > maxHeaderBytes {
				return nil, errors.New("headers exceed the size limit")
			}
			copied[index] = value
		}
		result[canonical] = copied
	}
	return result, nil
}

func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for _, character := range []byte(name) {
		if character >= 'a' && character <= 'z' ||
			character >= 'A' && character <= 'Z' ||
			character >= '0' && character <= '9' ||
			strings.ContainsRune("!#$%&'*+-.^_`|~", rune(character)) {
			continue
		}
		return false
	}
	return true
}

func forbiddenHeader(name string) bool {
	switch name {
	case "Authorization", "Proxy-Authorization", "Cookie", "Set-Cookie",
		"Connection", "Proxy-Connection", "Keep-Alive", "Transfer-Encoding",
		"Upgrade", "Trailer", "Te", "Host", "Content-Length":
		return true
	default:
		return false
	}
}

func validateStatusCode(code int) error {
	if code < 100 || code > 599 {
		return errors.New("local response contains an invalid status code")
	}
	return nil
}
