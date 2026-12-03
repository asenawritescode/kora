package script

import "context"

// DocProvider is the interface for document CRUD operations.
// Consumers that only need document access should accept this interface.
type DocProvider interface {
	GetDoc(doctype, name string) (map[string]any, error)
	GetList(doctype string, filters map[string]any, orderBy string, limit, offset int) ([]map[string]any, error)
	SaveDoc(doctype string, doc map[string]any, modifiedBy string) error
	CreateDoc(doctype string, doc map[string]any, owner, modifiedBy string) (map[string]any, error)
	DeleteDoc(doctype, name string) error
}

// CurrencyProvider is optionally implemented by a KoraProvider that can read the tenant shop
// currency. Without it kora.siteCurrency() answers the default currency.
type CurrencyProvider interface {
	SiteCurrency() (string, error)
}

// DocTypeChecker is optionally implemented by a DocProvider that can tell whether a
// record type is installed. It is a separate interface so DocProvider fakes need no change.
type DocTypeChecker interface {
	HasDocType(name string) bool
}

// SecretProvider is the interface for retrieving secrets.
type SecretProvider interface {
	GetSecret(key string) (string, error)
}

// HTTPProvider is the interface for making external HTTP requests.
type HTTPProvider interface {
	DoHTTP(req *HTTPRequest) (*HTTPResponse, error)
}

// ExternalEffectJournal must durably record the start of a non-transactional
// effect before the provider sends it. It is used by recoverable async hooks.
type ExternalEffectJournal interface {
	BeforeExternalEffect(context.Context) error
}

// ExternalEffectScopedProvider attaches a per-invocation effect journal.
type ExternalEffectScopedProvider interface {
	WithExternalEffectJournal(ExternalEffectJournal) KoraProvider
}

// ContextScopedProvider binds a provider to one execution's context, so the
// records a script saves run their own scripts inside that execution: within
// its deadline and in its tenant script slot.
type ContextScopedProvider interface {
	WithContext(context.Context) KoraProvider
}

// KoraProvider is the composed interface for backward compatibility.
type KoraProvider interface {
	DocProvider
	SecretProvider
	HTTPProvider
}

// LifecycleScopedProvider lets a provider carry the active lifecycle-script
// stack into nested operations. Implementations use it to prevent a script
// from recursively invoking itself while leaving other hooks enabled.
type LifecycleScopedProvider interface {
	WithLifecycleHook(doctype string, event Event, scriptName string) KoraProvider
}

// HTTPRequest represents an outgoing HTTP request from a script.
type HTTPRequest struct {
	Method  string
	URL     string
	Headers map[string]string
	Body    string
}

// HTTPResponse represents an HTTP response returned to a script.
type HTTPResponse struct {
	Status     int
	StatusText string
	Headers    map[string]string
	Body       []byte
}

// NoopProvider is a safe default that returns errors for all operations.
// Used when the script runner runs without engine integration (tests, validation).
type NoopProvider struct{}

func (NoopProvider) GetDoc(doctype, name string) (map[string]any, error) {
	return nil, nil
}
func (NoopProvider) GetList(doctype string, filters map[string]any, orderBy string, limit, offset int) ([]map[string]any, error) {
	return nil, nil
}
func (NoopProvider) SaveDoc(doctype string, doc map[string]any, modifiedBy string) error {
	return nil
}
func (NoopProvider) CreateDoc(doctype string, doc map[string]any, owner, modifiedBy string) (map[string]any, error) {
	return nil, nil
}
func (NoopProvider) DeleteDoc(doctype, name string) error {
	return nil
}
func (NoopProvider) GetSecret(key string) (string, error) {
	return "", nil
}
func (NoopProvider) DoHTTP(req *HTTPRequest) (*HTTPResponse, error) {
	return nil, nil
}
