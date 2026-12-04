package resources

import (
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/HugeSpaceship/HugeSpaceship/internal/resources"
	"github.com/HugeSpaceship/HugeSpaceship/internal/resources/backends"
	"github.com/HugeSpaceship/HugeSpaceship/internal/utils"
	"github.com/HugeSpaceship/HugeSpaceship/pkg/validation"
)

func GetResourceHandler(res *resources.ResourceManager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ok, hash := validation.IsHashValid(r.PathValue("hash"))
		if !ok {
			utils.HttpLog(w, http.StatusBadRequest, "Invalid resource hash")
			return
		}

		resReader, err := res.GetResource(r.Context(), hash)
		if err != nil {
			switch {
			case errors.Is(err, backends.ResourceMissingFromBackend):
				// Distinguishable from a plain "not found": the resource is
				// registered but its file is gone, so a re-upload can repair it.
				utils.HttpLog(w, http.StatusConflict, "Resource record exists but the file is missing")
				return
			case errors.Is(err, backends.ResourceNotFound):
				utils.HttpLog(w, http.StatusNotFound, "Resource not found")
				return
			default:
				utils.HttpLog(w, http.StatusInternalServerError, "Failed to get resource")
				slog.Error("Failed to open resource", slog.Any("err", err.Error()))
				return
			}
		}
		defer func(resReader io.ReadCloser) {
			err := resReader.Close()
			if err != nil {
				panic(err)
			}
		}(resReader)

		w.Header().Set("Content-Type", "application/octet-stream")
		_, err = io.Copy(w, resReader)
		if err != nil {
			slog.Error("Failed to write resource")
		}
	}
}
