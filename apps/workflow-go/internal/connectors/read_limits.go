package connectors

import (
	"io"
)

// ResponseTooLargeError marks a source response or file over
// maxSourceReadBytes. Retrying would read the same oversized body again.
const ResponseTooLargeError = "ResponseTooLargeError"

// maxSourceReadBytes caps one source read (an HTTP page, an S3 object or an
// SFTP file). Source reads are buffered in the activity worker, which every
// workspace shares, so an unbounded or endless response from a URL a pipeline
// author chose would otherwise grow until the worker runs out of memory.
// A variable so tests can lower it.
var maxSourceReadBytes int64 = 25 << 20

// maxErrorBodyBytes caps the part of an error response kept for the message.
const maxErrorBodyBytes = 4 << 10

// readSource reads at most maxSourceReadBytes from body and fails, without
// retries, when there is more.
func readSource(body io.Reader, what string) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, maxSourceReadBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxSourceReadBytes {
		return nil, permanent(ResponseTooLargeError, "%s is over the %d MB limit for one source read; lower the page size or split the file", what, maxSourceReadBytes>>20)
	}
	return data, nil
}

// errorBody returns the start of an error response for an error message.
func errorBody(body io.Reader) string {
	data, _ := io.ReadAll(io.LimitReader(body, maxErrorBodyBytes))
	return string(data)
}
