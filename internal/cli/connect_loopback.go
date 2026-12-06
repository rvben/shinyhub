package cli

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"time"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/spf13/cobra"
)

func desktopSession() bool {
	if os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_CLIENT") != "" || os.Getenv("SSH_TTY") != "" {
		return false
	}
	return runtime.GOOS == "darwin" || runtime.GOOS == "windows" || os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != ""
}

func authorizeCLI(cmd *cobra.Command, host string, f *connectFlags, loopback bool) (string, error) {
	if !loopback || f.noBrowser {
		return browserAuthorizeCLI(cmd, host, f)
	}
	if desktopSession() {
		token, err := desktopAuthorizeCLI(cmd, host, f.timeout)
		if token != "" || err != nil {
			return token, err
		}
	}
	// A browser on another machine cannot reach this process's listener. Start
	// a fresh device request, including a different credential and user code.
	device := *f
	device.noBrowser = true
	return browserAuthorizeCLI(cmd, host, &device)
}

// desktopAuthorizeCLI returns an empty token without an error only when a local
// listener or browser is unavailable and device authorization can take over.
func desktopAuthorizeCLI(cmd *cobra.Command, host string, timeout time.Duration) (string, error) {
	parent := cmd.Context()
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintln(cmd.ErrOrStderr(), "Local browser callback unavailable. Use the verification code below.")
		return "", nil
	}
	defer listener.Close()
	raw, err := generateLocalAPIKey()
	if err != nil {
		return "", fmt.Errorf("generate CLI credential: %w", err)
	}
	state := auth.HashAPIKey(raw)
	addr := listener.Addr().(*net.TCPAddr)
	if err = postCLIConnect(ctx, host, "register", map[string]any{
		"token_hash": state, "name": cliCredentialName(state), "callback_port": addr.Port,
	}); err != nil {
		return "", err
	}
	replies := make(chan loopbackReply, 1)
	server := &http.Server{
		Handler:           loopbackCallback(addr.String(), state, replies),
		ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second,
		IdleTimeout: 5 * time.Second, MaxHeaderBytes: 8 << 10,
	}
	stopped := make(chan error, 1)
	go func() { stopped <- server.Serve(listener) }()
	defer server.Close()
	// The launcher may wait for the browser to exit. Continue to accept the
	// callback while it runs, including when a new browser stays open.
	opened := make(chan error, 1)
	launch := launchBrowser
	go func() { opened <- launch(host + "/tokens?desktop_connect=" + state) }()
	fmt.Fprintln(cmd.ErrOrStderr(), "Approve this CLI in your browser. Waiting for approval…")
	for {
		select {
		case reply := <-replies:
			if reply.denied {
				return "", authErr("browser authorization was declined", "run `shinyhub connect "+host+"` to try again")
			}
			if err := postCLIConnect(ctx, host, "complete", map[string]any{"token": raw, "code": reply.code}); err != nil {
				return "", err
			}
			fmt.Fprintln(cmd.ErrOrStderr(), "✓ Browser approval received")
			return raw, nil
		case err := <-opened:
			if err != nil && ctx.Err() == nil {
				fmt.Fprintln(cmd.ErrOrStderr(), "The browser could not be opened. Use the verification code below.")
				return "", nil
			}
		case err := <-stopped:
			return "", fmt.Errorf("listen for browser approval: %w", err)
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return "", authErr("browser authorization timed out", "run `shinyhub connect "+host+"` to try again, or use --no-browser")
			}
			return "", ctx.Err()
		}
	}
}

type loopbackReply struct {
	code   string
	denied bool
}

func loopbackCallback(authority, state string, replies chan<- loopbackReply) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		if r.Host != authority || r.URL.Path != "/callback" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "GET required", http.StatusMethodNotAllowed)
			return
		}
		query := r.URL.Query()
		code := query.Get("code")
		if len(query["state"]) != 1 || subtle.ConstantTimeCompare([]byte(query.Get("state")), []byte(state)) != 1 {
			http.Error(w, "Invalid browser callback", http.StatusBadRequest)
			return
		}
		denied := len(query["error"]) == 1 && query.Get("error") == "access_denied" && !query.Has("code")
		if !denied {
			if len(query["code"]) != 1 || len(code) != 64 || query.Has("error") {
				http.Error(w, "Invalid approval code", http.StatusBadRequest)
				return
			}
			if _, err := hex.DecodeString(code); err != nil {
				http.Error(w, "Invalid approval code", http.StatusBadRequest)
				return
			}
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		message := "Approval received. Return to your terminal to finish connecting to ShinyHub."
		if denied {
			message = "Connection declined. You can close this tab and return to your terminal."
		}
		_, _ = io.WriteString(w, message)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case replies <- loopbackReply{code: code, denied: denied}:
		default:
		}
	})
}

func postCLIConnect(ctx context.Context, host, action string, fields map[string]any) error {
	body, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, host+"/api/auth/cli-connect/"+action, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := noRedirectHTTPClient().Do(req)
	if err != nil {
		return fmt.Errorf("%s CLI connection: %w", action, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		// Avoid printing a proxy's error body, which can reflect the credential.
		return &httpStatusError{Status: resp.StatusCode, msg: fmt.Sprintf("%s CLI connection: %s", action, resp.Status)}
	}
	return nil
}
