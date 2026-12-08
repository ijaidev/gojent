package llm

import "fmt"

// CacheTTL selects a provider prompt-cache time-to-live when supported.
type CacheTTL string

const (
	// CacheTTLDefault leaves the cache lifetime up to the provider default.
	CacheTTLDefault CacheTTL = ""
	// CacheTTL5m requests a five-minute prompt cache lifetime.
	CacheTTL5m CacheTTL = "5m"
	// CacheTTL1h requests a one-hour prompt cache lifetime.
	CacheTTL1h CacheTTL = "1h"
)

// PromptCacheConfig configures provider-neutral prompt caching for a request.
type PromptCacheConfig struct {
	// Enabled requests prompt caching when true.
	Enabled bool `json:"enabled,omitempty"`
	// TTL selects a requested cache lifetime when supported by the provider.
	TTL CacheTTL `json:"ttl,omitempty"`
	// Key provides an optional caller-supplied cache routing key when supported.
	Key string `json:"key,omitempty"`
}

// Validate checks that the prompt-cache configuration is internally consistent.
func (c *PromptCacheConfig) Validate() error {
	if c == nil {
		return nil
	}
	if !c.Enabled {
		if c.TTL != "" || c.Key != "" {
			return fmt.Errorf("%w: prompt cache ttl or key requires enabled prompt caching", ErrUnsupported)
		}
		return nil
	}
	switch c.TTL {
	case CacheTTLDefault, CacheTTL5m, CacheTTL1h:
		return nil
	default:
		return fmt.Errorf("%w: prompt cache ttl %q", ErrUnsupported, c.TTL)
	}
}

// Clone returns a copy of the prompt-cache configuration.
func (c *PromptCacheConfig) Clone() *PromptCacheConfig {
	if c == nil {
		return nil
	}
	clone := *c
	return &clone
}

// Active reports whether prompt caching is explicitly enabled.
func (c *PromptCacheConfig) Active() bool {
	return c != nil && c.Enabled
}
