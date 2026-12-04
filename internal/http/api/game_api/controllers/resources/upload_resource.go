// SPDX-License-Identifier: Apache-2.0

package resources

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/HugeSpaceship/HugeSpaceship/internal/model/auth"
	"github.com/HugeSpaceship/HugeSpaceship/internal/resources"
	"github.com/HugeSpaceship/HugeSpaceship/internal/utils"
	"github.com/HugeSpaceship/HugeSpaceship/pkg/validation"
)

func UploadResources(res *resources.ResourceManager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		session := utils.GetContextValue[auth.Session](r.Context(), "session")
		hash := r.PathValue("hash")

		if ok, _ := validation.IsHashValid(hash); !ok {
			utils.HttpLog(w, http.StatusBadRequest, "Invalid resource hash")
			return
		}

		result, err := res.UploadResource(r.Context(), hash, r.Body, r.ContentLength, session.UserID)
		if err != nil {
			switch {
			case errors.Is(err, resources.ErrResourceTooLarge):
				// Rejected before anything was written.
				utils.HttpLog(w, http.StatusRequestEntityTooLarge, "Resource is too large")
				return
			case errors.Is(err, resources.ErrInvalidResource):
				// Rejected before anything was written.
				utils.HttpLog(w, http.StatusBadRequest, "Invalid resource")
				return
			default:
				slog.Error("error saving resource", slog.Any("error", err))
				// A transient/backend failure: nothing half-written remains,
				// and the client may safely retry the upload.
				utils.HttpLog(w, http.StatusServiceUnavailable, "internal error in resource upload, please retry")
				return
			}
		}

		if result.Created {
			w.WriteHeader(http.StatusCreated)
			return
		}
		// Idempotent replay or reconciled upload: explicitly succeed without
		// writing the object a second time.
		w.WriteHeader(http.StatusOK)
	}
}
