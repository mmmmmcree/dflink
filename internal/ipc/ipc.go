package ipc

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"dflink/internal/config"
)

// Info describes a running local IPC daemon endpoint and bearer token.
type Info struct {
	Port  int    `json:"port"`
	PID   int    `json:"pid"`
	Token string `json:"token"`
}

func infoPath(configDir, role string) string {
	return filepath.Join(config.RuntimeDir(configDir), role+"-ipc.json")
}

func generateToken() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// Server serves bearer-authenticated JSON IPC over 127.0.0.1.
type Server struct {
	infoPath string
	info     Info
	ln       net.Listener
	httpSrv  *http.Server
}

// NewServer creates and binds a local loopback IPC server on port (0 for ephemeral).
// Fails cleanly if another live instance of role is already listening for configDir.
func NewServer(configDir, role string, port int, mux *http.ServeMux) (*Server, error) {
	path := infoPath(configDir, role)
	if raw, err := os.ReadFile(path); err == nil {
		var existing Info
		if json.Unmarshal(raw, &existing) == nil && existing.Port > 0 {
			if c, derr := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", existing.Port), 300*time.Millisecond); derr == nil {
				_ = c.Close()
				return nil, fmt.Errorf("%s daemon is already running (pid=%d port=%d)", role, existing.PID, existing.Port)
			}
		}
	}

	token, err := generateToken()
	if err != nil {
		return nil, err
	}
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	ln, err := net.Listen("tcp4", addr)
	if err != nil && port != 0 {
		ln, err = net.Listen("tcp4", "127.0.0.1:0")
	}
	if err != nil {
		return nil, fmt.Errorf("listen ipc %s: %w", addr, err)
	}
	actualPort := ln.Addr().(*net.TCPAddr).Port
	info := Info{
		Port:  actualPort,
		PID:   os.Getpid(),
		Token: token,
	}
	if err := config.SaveJSON(path, info); err != nil {
		_ = ln.Close()
		return nil, err
	}

	authHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		want := "Bearer " + token
		if subtle.ConstantTimeCompare([]byte(auth), []byte(want)) != 1 {
			WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		mux.ServeHTTP(w, r)
	})

	s := &Server{
		infoPath: path,
		info:     info,
		ln:       ln,
		httpSrv: &http.Server{
			Handler:           authHandler,
			ReadHeaderTimeout: 5 * time.Second,
		},
	}
	return s, nil
}

// RequireMethod rejects requests whose HTTP method does not match want.
func RequireMethod(w http.ResponseWriter, r *http.Request, want string) bool {
	if r.Method != want {
		WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
		return false
	}
	return true
}

// Info returns the bound IPC metadata.
func (s *Server) Info() Info {
	return s.info
}

// Start begins serving IPC requests in a background goroutine.
func (s *Server) Start() {
	go func() {
		_ = s.httpSrv.Serve(s.ln)
	}()
}

// Close shuts down the HTTP server and removes the IPC metadata file if it still belongs to us.
func (s *Server) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := s.httpSrv.Shutdown(ctx)
	if raw, rerr := os.ReadFile(s.infoPath); rerr == nil {
		var cur Info
		if json.Unmarshal(raw, &cur) == nil && cur.Token == s.info.Token {
			_ = os.Remove(s.infoPath)
		}
	}
	return err
}

// WriteJSON writes a JSON HTTP response.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// WriteError writes a JSON error response.
func WriteError(w http.ResponseWriter, status int, msg string) {
	WriteJSON(w, status, map[string]string{"error": msg})
}

// ReadJSON decodes a JSON request body.
func ReadJSON(r *http.Request, v any) error {
	defer r.Body.Close()
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	return json.Unmarshal(body, v)
}

// Client talks to a running local IPC daemon.
type Client struct {
	info Info
	http *http.Client
}

// NewClient loads IPC metadata for role ("master" or "slave") inside configDir.
func NewClient(configDir, role string) (*Client, error) {
	path := infoPath(configDir, role)
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%s daemon is not running (missing %s)", role, path)
		}
		return nil, err
	}
	var info Info
	if err := json.Unmarshal(data, &info); err != nil {
		return nil, fmt.Errorf("invalid ipc info %s: %w", path, err)
	}
	return &Client{
		info: info,
		http: &http.Client{Timeout: 60 * time.Second},
	}, nil
}

// Info returns the loaded IPC endpoint metadata.
func (c *Client) Info() Info {
	return c.info
}

// Get sends an authenticated GET request and decodes JSON into out.
func (c *Client) Get(ctx context.Context, path string, out any) error {
	return c.do(ctx, http.MethodGet, path, nil, out)
}

// Post sends an authenticated POST request with JSON body in and decodes JSON into out.
func (c *Client) Post(ctx context.Context, path string, in any, out any) error {
	return c.do(ctx, http.MethodPost, path, in, out)
}

func (c *Client) do(ctx context.Context, method, path string, in any, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	url := fmt.Sprintf("http://127.0.0.1:%d%s", c.info.Port, path)
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.info.Token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("daemon unreachable: %w", err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if out != nil && len(bytes.TrimSpace(respBody)) > 0 {
		_ = json.Unmarshal(respBody, out)
	}
	if resp.StatusCode >= 400 {
		var errObj struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(respBody, &errObj) == nil && errObj.Error != "" {
			return errors.New(errObj.Error)
		}
		return fmt.Errorf("ipc error %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return nil
}

// CoLocatedCaller sends low-timeout IPC notifications to a co-located peer daemon
// (e.g. Master yielding a co-located Slave) while suppressing retries against a dead
// PID:Port:Token tuple for 5 seconds so screen crossings never stall.
type CoLocatedCaller struct {
	mu        sync.Mutex
	deadKey   string
	deadUntil time.Time
}

// Post calls path on the co-located role daemon if running. It returns (true, nil)
// on success, (false, nil) when absent or suppressed, and (false, err) on failure.
func (c *CoLocatedCaller) Post(configDir, role, path string, in, out any) (bool, error) {
	if configDir == "" {
		return false, nil
	}
	cli, err := NewClient(configDir, role)
	if err != nil {
		return false, nil
	}
	info := cli.Info()
	key := fmt.Sprintf("%d:%d:%s", info.PID, info.Port, info.Token)
	c.mu.Lock()
	skip := key == c.deadKey && time.Now().Before(c.deadUntil)
	c.mu.Unlock()
	if skip {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := cli.Post(ctx, path, in, out); err == nil {
		c.mu.Lock()
		c.deadKey = ""
		c.deadUntil = time.Time{}
		c.mu.Unlock()
		return true, nil
	} else {
		c.mu.Lock()
		c.deadKey = key
		c.deadUntil = time.Now().Add(5 * time.Second)
		c.mu.Unlock()
		return false, err
	}
}
