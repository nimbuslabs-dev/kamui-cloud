package httpapi

import (
	"net/http"

	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/apierr"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/core"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/identity"
)

func (h *servicesHandler) WorkloadTelemetry(w http.ResponseWriter, r *http.Request) {
	project, id := r.PathValue("id"), r.PathValue("workload")
	if _, ok := h.authorize(w, r, project, identity.PermWorkloadRead); !ok {
		return
	}
	var sampler core.WorkloadSampler
	if h.engine != nil {
		sampler, _ = h.engine.Executor.(core.WorkloadSampler)
	}
	result, err := h.ops.SampleWorkload(r.Context(), project, id, sampler)
	if err != nil {
		servicesError(w, err)
		return
	}
	apierr.WriteJSON(w, http.StatusOK, result)
}
