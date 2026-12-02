package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

type K8sClient struct {
	baseURL   string
	tokenPath string
	client    *http.Client
}

const (
	saTokenPath = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	saCAPath    = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
)

func NewK8sClient() (*K8sClient, error) {
	host := os.Getenv("KUBERNETES_SERVICE_HOST")
	port := os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, fmt.Errorf("KUBERNETES_SERVICE_HOST/PORT not set — not running in-cluster")
	}
	if _, err := os.Stat(saTokenPath); err != nil {
		return nil, fmt.Errorf("service account token not found: %w", err)
	}
	ca, err := os.ReadFile(saCAPath)
	if err != nil {
		return nil, fmt.Errorf("service account CA not found: %w", err)
	}
	return newK8sClient("https://"+net.JoinHostPort(host, port), ca, saTokenPath)
}

// newK8sClient trusts only caPEM (the ServiceAccount's cluster CA) for the API
// server's certificate: the ServiceAccount token is never sent to a server that
// can't prove it is the API server.
func newK8sClient(baseURL string, caPEM []byte, tokenPath string) (*K8sClient, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("no certificates in the service account CA bundle")
	}
	return &K8sClient{
		baseURL:   baseURL,
		tokenPath: tokenPath,
		client: &http.Client{
			Timeout: 60 * time.Second,
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
			},
		},
	}, nil
}

func (c *K8sClient) token() (string, error) {
	data, err := os.ReadFile(c.tokenPath)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func (c *K8sClient) request(method, path string, body interface{}) ([]byte, int, error) {
	ct := ""
	if body != nil {
		ct = "application/json"
	}
	return c.do(method, path, ct, body)
}

func (c *K8sClient) do(method, path, contentType string, body interface{}) ([]byte, int, error) {
	var bodyReader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, 0, fmt.Errorf("marshal body: %w", err)
		}
		bodyReader = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, c.baseURL+path, bodyReader)
	if err != nil {
		return nil, 0, err
	}
	tok, err := c.token()
	if err != nil {
		return nil, 0, fmt.Errorf("read SA token: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	respData, err := io.ReadAll(resp.Body)
	return respData, resp.StatusCode, err
}

func (c *K8sClient) GetBytes(path string) ([]byte, int, error) {
	return c.request(http.MethodGet, path, nil)
}

func (c *K8sClient) Patch(path string, body interface{}) error {
	data, code, err := c.do(http.MethodPatch, path, "application/merge-patch+json", body)
	if err != nil {
		return err
	}
	if code < 200 || code >= 300 {
		return fmt.Errorf("PATCH %s → %d: %s", path, code, truncate(string(data), 300))
	}
	return nil
}

func (c *K8sClient) Get(path string) (map[string]interface{}, int, error) {
	data, code, err := c.request(http.MethodGet, path, nil)
	if err != nil {
		return nil, 0, err
	}
	if code == http.StatusNotFound {
		return nil, code, nil
	}
	if code < 200 || code >= 300 {
		return nil, code, fmt.Errorf("GET %s → %d: %s", path, code, truncate(string(data), 300))
	}
	var result map[string]interface{}
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, code, fmt.Errorf("unmarshal: %w", err)
	}
	return result, code, nil
}

// Wait loops retry a failed GET this many times, pollRetryWait apart, before
// giving up (variables so tests don't wait).
var (
	pollRetries   = 5
	pollRetryWait = 3 * time.Second
)

// getRetrying is Get for the wait loops of a long build: it retries errors that
// pass on their own (no connection, 403, 429, 5xx) a few times before returning
// them. While the storefront updates the tool it re-applies the builder's Roles,
// and for a few seconds the builder's requests can be refused; a build that has
// been installing Windows for an hour shouldn't fail on that.
func (c *K8sClient) getRetrying(path string) (map[string]interface{}, int, error) {
	for i := 0; ; i++ {
		obj, code, err := c.Get(path)
		if err == nil || i >= pollRetries || !transientGetError(code) {
			return obj, code, err
		}
		logf("GET %s failed, retrying: %v", path, err)
		time.Sleep(pollRetryWait)
	}
}

// transientGetError: the status of a failed Get (0 when there was no response)
// that is worth retrying.
func transientGetError(code int) bool {
	return code == 0 || code == http.StatusForbidden || code == http.StatusTooManyRequests || code >= 500
}

func (c *K8sClient) Create(path string, obj map[string]interface{}) (map[string]interface{}, error) {
	data, code, err := c.request(http.MethodPost, path, obj)
	if err != nil {
		return nil, err
	}
	if code < 200 || code >= 300 {
		return nil, fmt.Errorf("POST %s → %d: %s", path, code, truncate(string(data), 400))
	}
	var result map[string]interface{}
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, fmt.Errorf("unmarshal: %w", err)
	}
	return result, nil
}

func (c *K8sClient) Put(path string, obj map[string]interface{}) (map[string]interface{}, error) {
	data, code, err := c.request(http.MethodPut, path, obj)
	if err != nil {
		return nil, err
	}
	if code < 200 || code >= 300 {
		return nil, fmt.Errorf("PUT %s → %d: %s", path, code, truncate(string(data), 400))
	}
	var result map[string]interface{}
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, fmt.Errorf("unmarshal: %w", err)
	}
	return result, nil
}

func (c *K8sClient) Delete(path string) error {
	data, code, err := c.request(http.MethodDelete, path, nil)
	if err != nil {
		return err
	}
	if code >= 300 && code != http.StatusNotFound {
		return fmt.Errorf("DELETE %s → %d: %s", path, code, truncate(string(data), 200))
	}
	return nil
}

func nestedMap(obj map[string]interface{}, keys ...string) map[string]interface{} {
	cur := obj
	for _, k := range keys {
		if cur == nil {
			return nil
		}
		next, _ := cur[k].(map[string]interface{})
		cur = next
	}
	return cur
}

func nestedString(obj map[string]interface{}, keys ...string) string {
	if len(keys) == 0 {
		return ""
	}
	if len(keys) == 1 {
		s, _ := obj[keys[0]].(string)
		return s
	}
	m := nestedMap(obj, keys[:len(keys)-1]...)
	if m == nil {
		return ""
	}
	s, _ := m[keys[len(keys)-1]].(string)
	return s
}

// sleeper pauses a build's wait loop for d and reports whether the build was
// cancelled (Cancel wakes it at once). A nil sleeper sleeps and never cancels.
type sleeper func(d time.Duration) bool

func (s sleeper) sleep(d time.Duration) bool {
	if s == nil {
		time.Sleep(d)
		return false
	}
	return s(d)
}

func waitPhase(c *K8sClient, path, want string, timeout time.Duration, failed []string) (string, error) {
	return waitPhaseUntil(c, path, want, timeout, failed, nil)
}

// errCancelled stops a build's wait loops after Cancel.
var errCancelled = fmt.Errorf("build cancelled")

// waitPhaseUntil is waitPhase that also returns errCancelled once s reports the
// build cancelled.
func waitPhaseUntil(c *K8sClient, path, want string, timeout time.Duration, failed []string, s sleeper) (string, error) {
	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		if s != nil && s(0) {
			return last, errCancelled
		}
		obj, code, err := c.getRetrying(path)
		if err != nil {
			return last, err
		}
		if code == http.StatusNotFound {
			last = "NotFound"
			if s.sleep(5 * time.Second) {
				return last, errCancelled
			}
			continue
		}
		phase := nestedString(obj, "status", "phase")
		last = phase
		if phase == want {
			return phase, nil
		}
		for _, f := range failed {
			if phase == f {
				msg := conditionMessage(obj)
				return phase, fmt.Errorf("resource entered %s: %s", phase, msg)
			}
		}
		if s.sleep(8 * time.Second) {
			return last, errCancelled
		}
	}
	return last, fmt.Errorf("timeout waiting for phase %s (last %s)", want, last)
}

func conditionMessage(obj map[string]interface{}) string {
	st, _ := obj["status"].(map[string]interface{})
	if st == nil {
		return ""
	}
	conds, _ := st["conditions"].([]interface{})
	var parts []string
	for _, raw := range conds {
		cm, _ := raw.(map[string]interface{})
		if cm == nil {
			continue
		}
		msg, _ := cm["message"].(string)
		if msg != "" {
			parts = append(parts, msg)
		}
	}
	return strings.Join(parts, "; ")
}

func guestAgentConnected(obj map[string]interface{}) bool {
	st, _ := obj["status"].(map[string]interface{})
	if st == nil {
		return false
	}
	conds, _ := st["conditions"].([]interface{})
	for _, raw := range conds {
		cm, _ := raw.(map[string]interface{})
		if cm == nil {
			continue
		}
		t, _ := cm["type"].(string)
		s, _ := cm["status"].(string)
		if t == "AgentConnected" && s == "True" {
			return true
		}
	}
	return false
}

func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "…"
}

func logf(format string, args ...interface{}) {
	log.Printf("[windows-builder] "+format, args...)
}
