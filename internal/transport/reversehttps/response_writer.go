package reversehttps

import (
	"errors"
	"net/http"
)

type boundedResponseWriter struct {
	header      http.Header
	status      int
	body        []byte
	overflowed  bool
	wroteHeader bool
}

func newBoundedResponseWriter() *boundedResponseWriter {
	return &boundedResponseWriter{header: make(http.Header)}
}

func (writer *boundedResponseWriter) Header() http.Header {
	return writer.header
}

func (writer *boundedResponseWriter) WriteHeader(status int) {
	if writer.wroteHeader {
		return
	}
	writer.wroteHeader = true
	writer.status = status
}

func (writer *boundedResponseWriter) Write(contents []byte) (int, error) {
	if !writer.wroteHeader {
		writer.WriteHeader(http.StatusOK)
	}
	remaining := maxPayloadBytes - len(writer.body)
	if len(contents) > remaining {
		if remaining > 0 {
			writer.body = append(writer.body, contents[:remaining]...)
		}
		writer.overflowed = true
		return remaining, errors.New("local response exceeds the size limit")
	}
	writer.body = append(writer.body, contents...)
	return len(contents), nil
}

func (writer *boundedResponseWriter) result() (int, http.Header, []byte, error) {
	if !writer.wroteHeader {
		writer.status = http.StatusOK
	}
	if writer.overflowed {
		return 0, nil, nil, errors.New("local response exceeds the size limit")
	}
	if err := validateStatusCode(writer.status); err != nil {
		return 0, nil, nil, err
	}
	headers, err := validateResponseHeaders(writer.header)
	if err != nil {
		return 0, nil, nil, err
	}
	return writer.status, headers, append([]byte(nil), writer.body...), nil
}
