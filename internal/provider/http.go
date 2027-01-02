package provider

import (
	"fmt"
	"net/http"
	"time"
)

// headerTimeout bounds the wait for a response to start. It is long because a server may first have to load
// the model's weights, read a long prompt, or finish other requests.
const headerTimeout = 10 * time.Minute

// HTTPClient returns a client for a server whose address the user gave.
func HTTPClient() *http.Client {
	// Start from the default transport to keep its proxy settings and dial and TLS timeouts.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = headerTimeout
	return &http.Client{
		Transport: transport,
		// The user chose where the conversation goes; the server doesn't get to send it elsewhere.
		CheckRedirect: func(req *http.Request, _ []*http.Request) error {
			return fmt.Errorf("the server redirected to %s, which is not followed; if you trust that address, set it as the host", req.URL.Redacted())
		},
	}
}
