package localapi

import (
	"errors"
	"io/fs"
	"net/http"

	"imece/internal/blob"
	"imece/internal/node"
	"imece/internal/queue"
)

// badRequest marks an error caused by the request itself.
type badRequest struct{ error }

// statusOf maps an error of the node to an HTTP status.
func statusOf(err error) int {
	var bad badRequest
	var remote *node.RemoteError
	switch {
	case errors.As(err, &bad), errors.Is(err, queue.ErrInvalid):
		return http.StatusBadRequest
	case errors.Is(err, blob.ErrBadName), errors.Is(err, blob.ErrTooLarge), errors.Is(err, fs.ErrNotExist):
		return http.StatusBadRequest
	case errors.Is(err, queue.ErrNotFound), errors.Is(err, node.ErrNoJob):
		return http.StatusNotFound
	case errors.Is(err, queue.ErrState), errors.Is(err, queue.ErrStale),
		errors.Is(err, node.ErrLost), errors.Is(err, ErrStillCloning):
		return http.StatusConflict
	case errors.As(err, &remote):
		return http.StatusBadGateway
	}
	return http.StatusInternalServerError
}
