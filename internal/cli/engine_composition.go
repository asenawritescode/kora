package cli

import (
	purchasingengine "github.com/asenawritescode/kora/internal/application/purchasing/engineadapter"
	servicerequestengine "github.com/asenawritescode/kora/internal/application/servicerequest/engineadapter"
	"github.com/asenawritescode/kora/internal/engine"
)

// configureKoraDomainAdapters is the shared host composition point used by
// Engine serve and offline config import. Go-authored workflow actions belong
// here or in an adapter called here, so packs are validated against the same
// trusted registrations that the tenant runtime receives.
func configureKoraDomainAdapters(config *engine.Config) {
	purchasingengine.Configure(config)
	servicerequestengine.Configure(config)
}
