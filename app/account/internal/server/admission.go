package server

import (
	"context"
	"net/url"
	"time"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-pantheon/lares/app/account/internal/conf"
	"github.com/go-pantheon/lares/internal/admission"
)

type Status = admission.Status

// Admission adapts shared admission primitives with account SLI callbacks.
type Admission struct {
	*admission.Admission
	sli *sliRecorder
}

func NewAdmission() *Admission {
	a := &Admission{Admission: admission.NewAccount()}
	a.SetHooks(admission.Hooks{
		OnReject: func(dur time.Duration) {
			a.recorder().observeRejected(opOther, reasonAdmissionClosed, dur)
		},
		WrapHTTPContext: withSLIStart,
	})

	return a
}

func (a *Admission) recorder() *sliRecorder {
	if a != nil && a.sli != nil {
		return a.sli
	}

	return defaultSLIRecorder()
}

// Registration excludes the health listener from Kratos discovery.
func (a *Admission) Registration(label *conf.Label, httpURL, grpcURL *url.URL) []kratos.Option {
	return a.Admission.Registration(admission.Label{
		Service: label.Service,
		Profile: label.Profile,
		Version: label.Version,
		Color:   label.Color,
		Node:    label.Node,
	}, httpURL, grpcURL)
}

func Control(ctx context.Context, id string) (Status, error) {
	return admission.Control(ctx, id)
}
