package proxy

import "testing"

// Two accounts that share one proxy URL currently share one http.Client, hence
// one Transport, hence one keep-alive connection pool. Upstream then sees a
// single TCP connection serving several identities — the exact signature that
// gets a multi-account pool locked out. Isolating per account makes each
// account's egress independently observable.
func TestClientForProxyIsolatesPerAccount(t *testing.T) {
	const proxyURL = "http://127.0.0.1:9999"

	a := GetClientForProxyForAccount(proxyURL, "acct-a")
	b := GetClientForProxyForAccount(proxyURL, "acct-b")
	if a == b {
		t.Fatal("two accounts sharing a proxy URL must not share an http.Client")
	}
	if a.Transport == b.Transport {
		t.Fatal("two accounts sharing a proxy URL must not share a Transport")
	}

	// Same account must reuse its client: rebuilding a Transport per request
	// would leak connections and defeat keep-alive entirely.
	if again := GetClientForProxyForAccount(proxyURL, "acct-a"); again != a {
		t.Error("same account must reuse its client")
	}
}

func TestRestClientForProxyIsolatesPerAccount(t *testing.T) {
	const proxyURL = "http://127.0.0.1:9998"

	a := GetRestClientForProxyForAccount(proxyURL, "acct-a")
	b := GetRestClientForProxyForAccount(proxyURL, "acct-b")
	if a == b {
		t.Fatal("two accounts must not share a rest http.Client")
	}
	if again := GetRestClientForProxyForAccount(proxyURL, "acct-a"); again != a {
		t.Error("same account must reuse its rest client")
	}
}

func TestImageClientForProxyIsolatesPerAccount(t *testing.T) {
	const proxyURL = "http://127.0.0.1:9997"

	a := GetImageClientForProxyForAccount(proxyURL, "acct-a")
	b := GetImageClientForProxyForAccount(proxyURL, "acct-b")
	if a == b {
		t.Fatal("two accounts must not share an image http.Client")
	}
}

// With no proxy configured every account egresses from the same machine IP, so
// there is nothing to isolate and multiplying Transports would only waste
// sockets. The shared default client must stay shared.
func TestNoProxyKeepsSharedClient(t *testing.T) {
	a := GetClientForProxyForAccount("", "acct-a")
	b := GetClientForProxyForAccount("", "acct-b")
	if a != b {
		t.Error("no-proxy path must keep the shared default client")
	}
	if a != GetClientForProxy("") {
		t.Error("no-proxy path must return the same client as the legacy accessor")
	}
}

// An empty account id means "no identity to isolate" — callers that have no
// account in hand must still get the legacy shared client, not a fresh one per
// call.
func TestEmptyAccountFallsBackToSharedClient(t *testing.T) {
	const proxyURL = "http://127.0.0.1:9996"

	if a, b := GetClientForProxyForAccount(proxyURL, ""), GetClientForProxyForAccount(proxyURL, ""); a != b {
		t.Error("empty account id must reuse the shared per-proxy client")
	}
	if GetClientForProxyForAccount(proxyURL, "") != GetClientForProxy(proxyURL) {
		t.Error("empty account id must match the legacy accessor")
	}
}

// The legacy accessors must keep returning a shared client so the twelve
// existing call sites that pass only a proxy URL behave exactly as before.
func TestLegacyAccessorsUnchanged(t *testing.T) {
	const proxyURL = "http://127.0.0.1:9995"

	if GetClientForProxy(proxyURL) != GetClientForProxy(proxyURL) {
		t.Error("legacy client accessor must cache")
	}
	if GetRestClientForProxy(proxyURL) != GetRestClientForProxy(proxyURL) {
		t.Error("legacy rest accessor must cache")
	}
	// And they must not collide with the per-account entries.
	if GetClientForProxy(proxyURL) == GetClientForProxyForAccount(proxyURL, "acct-a") {
		t.Error("legacy client must not be the same object as an account-scoped client")
	}
}
