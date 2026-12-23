package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/controlplaneio/kubesec/v2/pkg/report"
	"github.com/controlplaneio/kubesec/v2/pkg/ruler"
	"github.com/in-toto/go-witness/cryptoutil"
	"github.com/in-toto/go-witness/dsse"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.uber.org/zap"
)

func parseEd25519PrivateKey(data []byte) (ed25519.PrivateKey, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("failed to PEM decode private key")
	}

	switch block.Type {
	case "PRIVATE KEY":
		key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, err
		}
		privKey, ok := key.(ed25519.PrivateKey)
		if !ok {
			return nil, errors.New("not an ed25519 private key")
		}
		return privKey, nil
	default:
		return nil, fmt.Errorf("unsupported PEM block type: %s", block.Type)
	}
}

type HandlerFunc func(c context.Context) error

type HTTPError interface {
	error
	Unwrap() error
	Msg() string
	Status() int
}

type httpError struct {
	err        error
	statusCode int
	msg        string // public message to provide to users
}

var (
	// check at compile time that httpError implements HTTPError correctly
	_ HTTPError = &httpError{}
)

func (he *httpError) Error() string {
	if he == nil || he.err == nil {
		return ""
	}
	return he.err.Error()
}

func (he *httpError) Unwrap() error {
	if he == nil {
		return nil
	}
	return he.err
}

func (he *httpError) Wrap(err error) *httpError {
	if he == nil {
		return nil
	}
	he.err = errors.Join(he.err, err)
	return he
}

func (he *httpError) Msg() string {
	if he == nil {
		return ""
	}
	// if a public message is set
	if he.msg != "" {
		return he.msg
	}

	// fallback generic responses based on status
	switch he.statusCode {
	case http.StatusBadRequest:
		return "Bad Request"
	case http.StatusUnauthorized:
		return "Unauthorized"
	case http.StatusForbidden:
		return "Forbidden"
	case http.StatusNotFound:
		return "Not Found"
	case http.StatusRequestEntityTooLarge:
		return "Request Entity Too Large"
	case http.StatusGatewayTimeout:
		return "Gateway Timeout"
	default:
		return "Internal Server Error"
	}
}
func (he *httpError) Status() int {
	if he == nil {
		return http.StatusOK
	}
	return he.statusCode
}

// In wrapping error treat all httpError types as nil-able
func WrapHTTPError(err error) *httpError {
	if err == nil {
		return nil
	}
	return &httpError{
		statusCode: http.StatusBadRequest,
		err:        err,
	}
}

// In wrapping error treat all httpError types as nil-able
func NewHTTPError(msg string) *httpError {
	return &httpError{
		statusCode: http.StatusBadRequest,
		msg:        msg,
		err:        errors.New(msg),
	}
}

func (he *httpError) WithStatus(status int) *httpError {
	if he == nil {
		return nil
	}
	he.statusCode = status
	return he
}

func (he *httpError) WithMsg(msg string) *httpError {
	if he == nil {
		return nil
	}
	he.msg = msg
	return he
}

func (he *httpError) Public() *httpError {
	if he == nil || he.err == nil {
		return he
	}
	he.msg = he.err.Error()
	return he
}

func (he *httpError) Private() *httpError {
	if he == nil {
		return nil
	}
	he.msg = ""
	return he
}

// errorHandler allows for writing a handler which can return an error then this
// function can handle it generically conforming to http.HandlerFunc.
func errorHandler(logger *zap.SugaredLogger, f func(http.ResponseWriter, *http.Request) *httpError) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if httpErr := f(w, r); httpErr != nil {
			logger.Errorf("%s %+v", httpErr.Msg(), httpErr.Error())
			http.Error(w, httpErr.Msg(), httpErr.Status())
		}
	}
}

func healthHandler(logger *zap.SugaredLogger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if _, err := io.WriteString(w, "OK\n"); err != nil {
			logger.Errorf("Writing health response failed: %v", err)
		}
	}
}

const (
	// DefaultMaxBodyBytes bounds the raw HTTP request payload accepted by / and /scan.
	DefaultMaxBodyBytes int64 = 10 << 20 // 10 MiB
	// DefaultMaxDocuments bounds physical YAML/JSON documents decoded per HTTP request.
	DefaultMaxDocuments = 256
	// DefaultMaxResources bounds total emitted resources (including expanded List items).
	DefaultMaxResources = 256
	// DefaultMaxListDepth bounds nested List expansion depth.
	DefaultMaxListDepth = 8
	// DefaultMaxJSONBytes bounds cumulative normalized JSON size across a scan.
	DefaultMaxJSONBytes int64 = 32 << 20 // 32 MiB
	// DefaultScanTimeout bounds per-request scan execution time.
	DefaultScanTimeout = 30 * time.Second
)

// Limits configures per-request resource budgets for the HTTP server.
type Limits struct {
	MaxBodyBytes int64
	Decode       ruler.DecodeLimits
	ScanTimeout  time.Duration
}

// DefaultLimits returns conservative resource budgets for HTTP scanning.
func DefaultLimits() Limits {
	return Limits{
		MaxBodyBytes: DefaultMaxBodyBytes,
		Decode: ruler.DecodeLimits{
			MaxDocuments: DefaultMaxDocuments,
			MaxResources: DefaultMaxResources,
			MaxListDepth: DefaultMaxListDepth,
			MaxJSONBytes: DefaultMaxJSONBytes,
		},
		ScanTimeout: DefaultScanTimeout,
	}
}

func newMux(logger *zap.SugaredLogger, keypath string, schemaConfig ruler.SchemaConfig) *http.ServeMux {
	return newMuxWithLimits(logger, keypath, schemaConfig, DefaultLimits())
}

func newMuxWithLimits(logger *zap.SugaredLogger, keypath string, schemaConfig ruler.SchemaConfig, limits Limits) *http.ServeMux {
	schemaValidator := ruler.NewSchemaValidator(schemaConfig)
	mux := http.NewServeMux()
	mux.Handle("/", scanHandler(logger, keypath, schemaConfig, schemaValidator, limits))
	mux.Handle("/scan", scanHandler(logger, keypath, schemaConfig, schemaValidator, limits))
	mux.Handle("/metrics", promhttp.Handler())
	mux.HandleFunc("/healthz", healthHandler(logger))
	return mux
}

// ListenAndServe starts a web server and waits for SIGTERM
func ListenAndServe(
	addr string,
	timeout time.Duration,
	logger *zap.SugaredLogger,
	stopCh <-chan struct{},
	keypath string,
	schemaConfig ruler.SchemaConfig,
) {
	mux := newMux(logger, keypath, schemaConfig)

	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      1 * time.Minute,
		IdleTimeout:       15 * time.Second,
	}

	logger.Infof("Starting HTTP server on %s", addr)

	// run server in background
	go func() {
		if err := srv.ListenAndServe(); err != http.ErrServerClosed {
			logger.Fatalf("HTTP server crashed %v", err)
		}
	}()

	// wait for SIGTERM or SIGINT
	<-stopCh
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	if err := srv.Shutdown(ctx); err != nil {
		logger.Errorf("HTTP server graceful shutdown failed %v", err)
	} else {
		logger.Info("HTTP server stopped")
	}
}

var shutdownSignals = []os.Signal{os.Interrupt, syscall.SIGTERM}
var onlyOneSignalHandler = make(chan struct{})

func SetupSignalHandler() (stopCh <-chan struct{}) {
	close(onlyOneSignalHandler)
	stop := make(chan struct{})
	c := make(chan os.Signal, 2)
	signal.Notify(c, shutdownSignals...)
	go func() {
		<-c
		close(stop)
		<-c
		os.Exit(1)
	}()

	return stop
}

func retrieveRequestData(r *http.Request) ([]byte, error) {
	// TODO: Implement breaking change respecting header Content-Type
	// contentType := r.Header.Get("Content-Type")
	// err := r.ParseForm()
	// formData := r.Form.Get(formPrefix)

	if r.Body == nil {
		return nil, nil
	}

	body, err := io.ReadAll(r.Body)
	closeErr := r.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("failed reading request body: %w", err)
	}
	if closeErr != nil {
		return nil, closeErr
	}

	return bytes.TrimPrefix(body, []byte("file=")), nil
}

func scanHandler(logger *zap.SugaredLogger, keypath string, schemaConfig ruler.SchemaConfig, schemaValidator *ruler.SchemaValidator, limits Limits) http.Handler {
	return errorHandler(logger, func(w http.ResponseWriter, r *http.Request) *httpError {
		if r.Method == http.MethodGet {
			http.Redirect(w, r, "https://kubesec.io", http.StatusSeeOther)
			return nil
		}

		// fail early if no in-toto signing key is configured for this server
		if r.URL.Query().Get("in-toto") != "" && keypath == "" {
			return NewHTTPError("attempted to serve an in-toto payload but no key is available").
				WithStatus(http.StatusInternalServerError)
		}

		if limits.MaxBodyBytes > 0 && r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, limits.MaxBodyBytes)
		}

		const fileName = "API"
		body, err := retrieveRequestData(r)
		if err != nil {
			var maxBytesErr *http.MaxBytesError
			if errors.As(err, &maxBytesErr) {
				return NewHTTPError("request body too large").
					WithStatus(http.StatusRequestEntityTooLarge).Wrap(err)
			}
			return WrapHTTPError(err).WithStatus(http.StatusBadRequest)
		}

		// Extract rule IDs from query params
		// Supports multiple e.g. ?rule=Foo&rule=Bar, scans all if unset
		var ruleIDs []string
		if rules, ok := r.URL.Query()["rule"]; ok {
			ruleIDs = append(ruleIDs, rules...)
		}

		var payload interface{}
		ruleset, err := ruler.NewRuleset(logger, ruleIDs...)
		if err != nil {
			return WrapHTTPError(err).WithStatus(http.StatusBadRequest).Public()
		}

		scanCtx := r.Context()
		if limits.ScanTimeout > 0 {
			var cancel context.CancelFunc
			scanCtx, cancel = context.WithTimeout(scanCtx, limits.ScanTimeout)
			defer cancel()
		}

		reports, err := ruleset.RunWithOptions(scanCtx, fileName, body, ruler.ScanOptions{
			Schema:    schemaConfig,
			Limits:    limits.Decode,
			Validator: schemaValidator,
		})
		if err != nil {
			var limitErr *ruler.InputLimitError
			if errors.As(err, &limitErr) {
				return WrapHTTPError(limitErr).WithStatus(http.StatusRequestEntityTooLarge).Public()
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return NewHTTPError("scan timed out").WithStatus(http.StatusGatewayTimeout).Wrap(err)
			}
			if errors.Is(err, context.Canceled) {
				logger.Debugf("Scan request canceled by client: %v", err)
				return nil
			}
			return WrapHTTPError(err).WithStatus(http.StatusBadRequest).Public() // pass through report error
		}

		if err := scanCtx.Err(); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return NewHTTPError("scan timed out").WithStatus(http.StatusGatewayTimeout).Wrap(err)
			}
			logger.Debugf("Scan request canceled before response write: %v", err)
			return nil
		}

		if r.URL.Query().Get("in-toto") != "" {
			keyData, err := os.ReadFile(keypath)
			if err != nil {
				return NewHTTPError("attempted to serve an in-toto payload but the key is unavailable").
					WithStatus(http.StatusInternalServerError).Wrap(err)
			}

			privKey, err := parseEd25519PrivateKey(keyData)
			if err != nil {
				return NewHTTPError("failed to parse private key").
					WithStatus(http.StatusInternalServerError).Wrap(err)
			}

			signer := cryptoutil.NewED25519Signer(privKey)
			keyID, err := signer.KeyID()
			if err != nil {
				return NewHTTPError("failed to compute key ID").
					WithStatus(http.StatusInternalServerError).Wrap(err)
			}

			linkMb := ruler.GenerateInTotoLink(reports, body)

			payloadBytes, err := json.Marshal(linkMb.Signed)
			if err != nil {
				return NewHTTPError("failed to marshal link payload").
					WithStatus(http.StatusInternalServerError).Wrap(err)
			}

			envelope, err := dsse.Sign(
				"https://in-toto.io/Statement/v0.1",
				bytes.NewReader(payloadBytes),
				dsse.SignWithSigners(signer),
			)
			if err != nil {
				return NewHTTPError("could not sign in-toto link").
					WithStatus(http.StatusInternalServerError).Wrap(err)
			}

			for _, sig := range envelope.Signatures {
				linkMb.Signatures = append(linkMb.Signatures, ruler.InTotoSignature{
					KeyID:       keyID,
					Sig:         hex.EncodeToString(sig.Signature),
					Certificate: "",
				})
			}

			payload = map[string]interface{}{
				"reports": reports,
				"link":    linkMb,
			}
		} else {
			payload = reports
		}

		res, err := json.Marshal(payload)
		if err != nil {
			return NewHTTPError("failed to marshal JSON").
				WithStatus(http.StatusInternalServerError).Wrap(err)
		}

		formattedOutput, err := report.PrettyJSON(res)
		if err != nil {
			return NewHTTPError("failed to pretty format the JSON report").
				WithStatus(http.StatusInternalServerError).Wrap(err)
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write(append(formattedOutput, '\n')); err != nil {
			logger.Errorf("Writing response failed: %v", err)
		}
		return nil
	})
}
