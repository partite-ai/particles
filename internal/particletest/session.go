package particletest

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/partite-ai/particles/credentials"
	credmem "github.com/partite-ai/particles/credentials/memory"
	"github.com/partite-ai/particles/internal/osmount"
	"github.com/partite-ai/particles/kv"
	kvmem "github.com/partite-ai/particles/kv/memory"
	"github.com/partite-ai/particles/quotafs"
	"github.com/partite-ai/particles/runtime"
)

// harnessHost is where library.ts sends its requests to the host. It
// resolves to nothing (RFC 2606), and no request to it leaves the
// process: guestHTTP hands them to the test's session.
const harnessHost = "particle-test.invalid"

// session is one test's particle and the state around it, driven by the
// test through its library (library.ts or particle_test.py). Each request names an operation in its path
// and carries its arguments as JSON (see do).
//
// The particle and the test are separate instances, each running on its
// own goroutine. `call` starts the particle on a tool call and returns;
// the test then asks for events with `next`, which waits for one. When
// the particle sends an HTTP request, its goroutine waits in RoundTrip
// while the test gets the request as an event, decides on the answer and
// sends it with `respond`.
type session struct {
	runner *runner
	ctx    context.Context // ends with the test
	out    output

	// The particle's stores: new ones each time the test begins a space.
	creds credentials.Store
	kv    kv.Store

	events chan event

	// life guards the particle's instance, and is held while one starts
	// or closes. What a running particle uses is under mu instead, which
	// is only ever held briefly.
	life     sync.Mutex
	particle *runtime.Particle // nil until a call needs it
	release  func()            // releases particle's mounts
	dirs     map[string]string // host directory of each regular mount
	omitted  map[string]bool   // regular mounts the particle goes without
	calling  bool
	calls    sync.WaitGroup

	mu      sync.Mutex
	waiting map[int]chan answer // particle requests awaiting an answer, by id
	nextID  int
	clock   clock
}

// clock is the particle's clock, as library.ts sends it.
type clock struct {
	StoppedAt *int64 `json:"stoppedAt"` // Unix milliseconds; nil while it runs
	Offset    int64  `json:"offset"`    // milliseconds ahead of the host's
}

// now is the wall clock the particle reads.
func (s *session) now() time.Time {
	s.mu.Lock()
	c := s.clock
	s.mu.Unlock()
	if c.StoppedAt != nil {
		return time.UnixMilli(*c.StoppedAt)
	}
	return time.Now().Add(time.Duration(c.Offset) * time.Millisecond)
}

// event is what `next` returns: a request the particle sent, or the
// result of the call.
type event struct {
	Type string `json:"type"` // "request" or "result"

	ID      int         `json:"id,omitempty"`
	Method  string      `json:"method,omitempty"`
	URL     string      `json:"url,omitempty"`
	Headers [][2]string `json:"headers,omitempty"`
	Body    string      `json:"body"` // base64

	Value json.RawMessage `json:"value,omitempty"`
	Error *callError      `json:"error,omitempty"`
}

type callError struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
}

// answer is how the test wants one of the particle's requests answered:
// by the network if Live, with a failure if NetworkError, or with the
// response given.
type answer struct {
	Live         bool        `json:"live"`
	NetworkError string      `json:"networkError"`
	Status       int         `json:"status"`
	Headers      [][2]string `json:"headers"`
	Body         []byte      `json:"body"`
}

// ---- The test's side -----------------------------------------------------

// guestHTTP is a test file's HTTP client.
type guestHTTP struct {
	s       *session // nil while the file is only listing its tests
	network *http.Client
}

func (g guestHTTP) Do(req *http.Request) (*http.Response, error) {
	if req.URL.Hostname() != harnessHost {
		return g.network.Do(req)
	}
	if g.s == nil {
		return nil, errors.New("not in a test")
	}
	var args []byte
	if req.Body != nil {
		defer req.Body.Close()
		var err error
		if args, err = io.ReadAll(req.Body); err != nil {
			return nil, err
		}
	}
	var reply struct {
		Value any    `json:"value"`
		Error string `json:"error,omitempty"`
	}
	value, err := g.s.do(path.Base(req.URL.Path), args)
	if err != nil {
		reply.Error = err.Error()
	} else {
		reply.Value = value
	}
	data, err := json.Marshal(reply)
	if err != nil {
		return nil, err
	}
	return response(req, http.StatusOK, http.Header{"Content-Type": {"application/json"}}, data), nil
}

func response(req *http.Request, status int, header http.Header, body []byte) *http.Response {
	return &http.Response{
		Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
		StatusCode:    status,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        header,
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       req,
	}
}

// do performs one of the test's operations.
func (s *session) do(op string, data []byte) (any, error) {
	var args struct {
		// call, respond
		Tool  string          `json:"tool"`
		Args  json.RawMessage `json:"args"`
		ID    int             `json:"id"`
		Clock clock           `json:"clock"`
		// kv.*
		Key    string `json:"key"`
		Prefix string `json:"prefix"`
		// mounts.*
		Mount string `json:"mount"`
		Path  string `json:"path"`
		Data  []byte `json:"data"`
	}
	if err := json.Unmarshal(data, &args); err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	switch op {
	case "begin":
		s.life.Lock()
		defer s.life.Unlock()
		if s.calling {
			return nil, errors.New("a call to the particle is still running")
		}
		s.clear()
		s.creds = credmem.New().Scoped(s.runner.manifest.Name)
		s.kv = kvmem.New().Scoped(s.runner.manifest.Name)
		hosts := []string{}
		for _, h := range s.runner.manifest.Capabilities.HTTP.AllowedHosts {
			hosts = append(hosts, strings.ToLower(h))
		}
		return map[string]any{"allowedHosts": hosts}, nil

	case "call":
		return nil, s.start(args.Clock, func(p *runtime.Particle) (json.RawMessage, error) {
			return p.CallTool(s.ctx, args.Tool, args.Args)
		})
	case "ping":
		return nil, s.start(args.Clock, s.ping)
	case "next":
		select {
		case ev := <-s.events:
			return ev, nil
		case <-s.ctx.Done():
			return nil, s.ctx.Err()
		}
	case "respond":
		var a answer
		if err := json.Unmarshal(data, &a); err != nil {
			return nil, fmt.Errorf("respond: %w", err)
		}
		s.mu.Lock()
		s.clock = args.Clock
		ch := s.waiting[args.ID]
		delete(s.waiting, args.ID)
		s.mu.Unlock()
		if ch != nil {
			ch <- a // buffered
		}
		return nil, nil
	case "restart":
		s.life.Lock()
		defer s.life.Unlock()
		if s.calling {
			return nil, errors.New("t.restart: a call to the particle is still running: await it first")
		}
		s.discard()
		return nil, nil

	case "kv.get":
		v, ok, err := s.kv.Get(s.ctx, args.Key)
		if err != nil || !ok {
			return nil, err
		}
		return v, nil
	case "kv.set":
		var kv struct {
			Value string `json:"value"`
		}
		if err := json.Unmarshal(data, &kv); err != nil {
			return nil, err
		}
		return nil, s.kv.Set(s.ctx, args.Key, kv.Value)
	case "kv.delete":
		return nil, s.kv.Delete(s.ctx, args.Key)
	case "kv.list":
		keys, err := s.kv.List(s.ctx, args.Prefix)
		if keys == nil {
			keys = []string{}
		}
		return keys, err

	case "credentials.set":
		return nil, s.setCredential(data)

	case "mounts.omit":
		return nil, s.omitMount(args.Mount)
	case "mounts.write", "mounts.read", "mounts.list":
		return s.mountOp(op, args.Mount, args.Path, args.Data)
	}
	return nil, fmt.Errorf("unknown operation %q", op)
}

// start runs f on the particle in the background, bringing up an
// instance if there isn't one, and sends its result as an event.
func (s *session) start(c clock, f func(*runtime.Particle) (json.RawMessage, error)) error {
	s.life.Lock()
	defer s.life.Unlock()
	if s.calling {
		return errors.New("a call to the particle is still running")
	}
	s.mu.Lock()
	s.clock = c
	s.mu.Unlock()
	if s.particle == nil {
		if err := s.instantiate(); err != nil {
			return fmt.Errorf("start the particle: %w", err)
		}
	}
	s.calling = true
	p := s.particle
	s.calls.Go(func() {
		value, err := f(p)
		ev := event{Type: "result", Value: value}
		if err != nil {
			ev.Value, ev.Error = nil, s.callError(err)
		}
		s.life.Lock()
		s.calling = false
		s.life.Unlock()
		select {
		case s.events <- ev:
		case <-s.ctx.Done():
		}
	})
	return nil
}

func (s *session) ping(p *runtime.Particle) (json.RawMessage, error) {
	res, err := p.Ping(s.ctx)
	if err != nil {
		return nil, err
	}
	status := map[runtime.PingStatus]string{
		runtime.PingStatusOK:        "ok",
		runtime.PingStatusDegraded:  "degraded",
		runtime.PingStatusUnhealthy: "unhealthy",
	}[res.Status]
	return json.Marshal(struct {
		Status  string `json:"status"`
		Message string `json:"message,omitempty"`
		Details string `json:"details,omitempty"`
	}{status, res.Message, res.Details})
}

// callError describes a failed call to the test, and logs what the test
// isn't told: the particle's own account of it.
func (s *session) callError(err error) *callError {
	var (
		te *runtime.ToolError
		he *runtime.HealthError
	)
	switch {
	case errors.As(err, &te):
		kind := map[runtime.ToolErrorKind]string{
			runtime.ToolErrorKindNotFound:         "not-found",
			runtime.ToolErrorKindInvalidArguments: "invalid-arguments",
			runtime.ToolErrorKindHandlerError:     "handler-error",
			runtime.ToolErrorKindCapabilityDenied: "capability-denied",
		}[te.Kind]
		if te.Kind == runtime.ToolErrorKindNotFound {
			return &callError{Kind: kind, Message: "the particle has no such tool"}
		}
		s.logStack(te.Stack, te.Stderr)
		return &callError{Kind: kind, Message: te.Message}
	case errors.As(err, &he):
		if he.NotImplemented {
			return &callError{Kind: "not-implemented", Message: "the particle has no ping handler"}
		}
		s.logStack(he.Stack, he.Stderr)
		return &callError{Kind: "handler-error", Message: he.Message}
	}
	return &callError{Kind: "crashed", Message: err.Error()}
}

// logStack adds a handler's traceback to the output. The JS runtime has
// logged its own already.
func (s *session) logStack(stack, stderr string) {
	if s.runner.manifest.ResolvedRuntime() == runtime.RuntimeJS {
		return
	}
	if stderr == "" {
		stderr = stack
	}
	if stderr != "" {
		s.out.add(stderr)
	}
}

// ---- The particle's side -------------------------------------------------

// instantiate starts the particle. s.life is held.
func (s *session) instantiate() error {
	mounts, release, err := s.mounts()
	if err != nil {
		return err
	}
	p, err := s.runner.opts.Runtime.NewParticle(s.ctx, s.runner.opts.Particle, s.creds, s.kv, mounts,
		runtime.WithLog(s.logParticle),
		runtime.WithStdout(s.out.stdout("particle")),
		runtime.WithClock(s.now),
		runtime.WithHTTPClient(func(policy *runtime.HTTPPolicy) runtime.HTTPDoer {
			// The session is the client's transport, rather than the
			// client itself, so redirects are followed as they are in
			// production, and each hop can be mocked.
			return &http.Client{Transport: s, CheckRedirect: policy.CheckRedirect}
		}))
	if err != nil {
		release()
		return err
	}
	s.particle, s.release = p, release
	return nil
}

func (s *session) logParticle(_ context.Context, level runtime.LogLevel, _, message string) {
	s.out.add(fmt.Sprintf("particle [%s] %s", level, s.runner.particleMap.rewrite(message)))
}

// RoundTrip sends one of the particle's requests: it asks the test for
// the answer, and goes to the network if the test says to.
func (s *session) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		var err error
		body, err = io.ReadAll(req.Body)
		req.Body.Close()
		if err != nil {
			return nil, err
		}
	}
	headers := [][2]string{}
	for name, values := range req.Header {
		for _, v := range values {
			headers = append(headers, [2]string{name, v})
		}
	}

	ch := make(chan answer, 1)
	s.mu.Lock()
	s.nextID++
	id := s.nextID
	s.waiting[id] = ch
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.waiting, id)
		s.mu.Unlock()
	}()

	select {
	case s.events <- event{
		Type: "request", ID: id, Method: req.Method, URL: req.URL.String(),
		Headers: headers, Body: base64.StdEncoding.EncodeToString(body),
	}:
	case <-req.Context().Done():
		return nil, req.Context().Err()
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
	var a answer
	select {
	case a = <-ch:
	case <-req.Context().Done():
		return nil, req.Context().Err()
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}

	switch {
	case a.Live:
		live := req.Clone(req.Context())
		if req.Body != nil {
			live.Body = io.NopCloser(bytes.NewReader(body))
		}
		return s.runner.opts.Network.RoundTrip(live)
	case a.NetworkError != "":
		return nil, errors.New(a.NetworkError)
	}
	header := http.Header{}
	for _, h := range a.Headers {
		header.Add(h[0], h[1])
	}
	return response(req, a.Status, header, a.Body), nil
}

// discard closes the particle's instance, if there is one. s.life is held.
func (s *session) discard() {
	if s.particle == nil {
		return
	}
	_ = s.particle.Close(context.Background())
	s.release()
	s.particle, s.release = nil, nil
}

// close ends the session, once the call in progress has (s.ctx is
// cancelled), and deletes what it made.
func (s *session) close() {
	s.calls.Wait()
	s.life.Lock()
	defer s.life.Unlock()
	s.clear()
}

// clear closes the particle and deletes its mounts. s.life is held.
func (s *session) clear() {
	s.discard()
	for _, dir := range s.dirs {
		_ = os.RemoveAll(dir)
	}
	s.dirs, s.omitted = nil, nil
}

// ---- Credentials ---------------------------------------------------------

// setCredential configures one of the particle's credentials, as setup
// would from what the user types.
func (s *session) setCredential(data []byte) error {
	var args struct {
		Name     string                  `json:"name"`
		Method   string                  `json:"method"`
		Value    string                  `json:"value"`
		Username string                  `json:"username"`
		Password string                  `json:"password"`
		Location *runtime.APIKeyLocation `json:"location"`
	}
	if err := json.Unmarshal(data, &args); err != nil {
		return err
	}
	decl, ok := s.runner.manifest.Credentials[args.Name]
	if !ok {
		return fmt.Errorf("t.credentials.set: the particle declares no credential %q", args.Name)
	}
	method, ok := decl.Methods[args.Method]
	if !ok {
		return fmt.Errorf("t.credentials.set: credential %q has no method %q", args.Name, args.Method)
	}

	var meta credentials.Metadata
	secret := credentials.Secret{Value: []byte(args.Value)}
	switch method.Kind {
	case runtime.MethodBasic:
		if args.Username == "" {
			return fmt.Errorf("t.credentials.set: %s.%s is a basic credential: give it { username, password }", args.Name, args.Method)
		}
		meta = credentials.BasicMeta{Username: args.Username}
		secret = credentials.Secret{Role: credentials.SecretRolePassword, Value: []byte(args.Password)}
	case runtime.MethodOAuth2:
		meta = credentials.OAuth2Meta{}
		secret = credentials.Secret{Role: credentials.SecretRoleAccessToken, Value: credentials.AccessToken{Token: args.Value}.Marshal()}
	case runtime.MethodAPIKey:
		loc := args.Location
		if method.APIKey != nil && method.APIKey.Location != nil {
			loc = method.APIKey.Location
		}
		if loc == nil {
			return fmt.Errorf("t.credentials.set: %s.%s doesn't declare a location: give it { value, location }", args.Name, args.Method)
		}
		kind, ok := map[runtime.APIKeyLocationKind]credentials.ApplyKind{
			runtime.APIKeyLocationHeader:     credentials.ApplyHeader,
			runtime.APIKeyLocationAuthScheme: credentials.ApplyAuthScheme,
			runtime.APIKeyLocationQueryParam: credentials.ApplyQueryParam,
		}[loc.Kind]
		if !ok {
			return fmt.Errorf("t.credentials.set: unknown location kind %q", loc.Kind)
		}
		meta = credentials.APIKeyMeta{Location: credentials.ApplySpec{Kind: kind, Name: loc.Name, Scheme: loc.Scheme}}
		secret.Role = credentials.SecretRoleKey
	case runtime.MethodSigningKey:
		meta = credentials.SigningKeyMeta{Algorithm: string(method.SigningKey.Algorithm)}
		secret.Role = credentials.SecretRoleKey
	case runtime.MethodRaw:
		meta = credentials.RawMeta{}
		secret.Role = credentials.SecretRoleValue
	default:
		return fmt.Errorf("t.credentials.set: unsupported credential type %q", method.Kind)
	}
	_, err := s.creds.Put(s.ctx, args.Name, args.Method, meta, secret)
	return err
}

// ---- Mounts --------------------------------------------------------------

// mountDir returns the host directory standing in for a regular mount,
// making it on first use. s.life is held.
func (s *session) mountDir(name string) (string, error) {
	if _, ok := s.runner.manifest.Capabilities.Filesystem.Mounts[name]; !ok {
		return "", fmt.Errorf("the particle declares no mount %q", name)
	}
	if s.omitted[name] {
		return "", fmt.Errorf("mount %q was omitted", name)
	}
	if dir, ok := s.dirs[name]; ok {
		return dir, nil
	}
	dir, err := os.MkdirTemp("", "particle-test-*")
	if err != nil {
		return "", err
	}
	if s.dirs == nil {
		s.dirs = map[string]string{}
	}
	s.dirs[name] = dir
	return dir, nil
}

// omitMount leaves an optional mount out of the instances to come, as if
// the user hadn't mapped it.
func (s *session) omitMount(name string) error {
	s.life.Lock()
	defer s.life.Unlock()
	decls := s.runner.manifest.Capabilities.Filesystem
	decl, ok := decls.Mounts[name]
	if _, temp := decls.Temp[name]; temp {
		return fmt.Errorf("t.mounts.omit: %q is a temp mount, which a particle always has", name)
	}
	if !ok {
		return fmt.Errorf("t.mounts.omit: the particle declares no mount %q", name)
	}
	if decl.Required {
		return fmt.Errorf("t.mounts.omit: mount %q is required, so the particle never runs without it", name)
	}
	if s.particle != nil {
		return fmt.Errorf("t.mounts.omit: the particle is running with mount %q: omit it before the first call, or after t.restart()", name)
	}
	if s.omitted == nil {
		s.omitted = map[string]bool{}
	}
	s.omitted[name] = true
	return nil
}

// mounts opens the mounts the particle declares: the test's directory
// for a regular one, unless it's omitted, and a new directory, with its
// size limit, for a temp one. s.life is held.
func (s *session) mounts() (_ map[string]fs.FS, release func(), err error) {
	var cleanup []func()
	release = func() {
		for i := len(cleanup) - 1; i >= 0; i-- {
			cleanup[i]()
		}
	}
	defer func() {
		if err != nil {
			release()
		}
	}()
	out := map[string]fs.FS{}
	decls := s.runner.manifest.Capabilities.Filesystem
	for name := range decls.Mounts {
		if s.omitted[name] {
			continue
		}
		dir, err := s.mountDir(name)
		if err != nil {
			return nil, nil, err
		}
		mount, err := osmount.New(dir)
		if err != nil {
			return nil, nil, err
		}
		cleanup = append(cleanup, func() { _ = mount.Close() })
		out[name] = mount
	}
	for name, decl := range decls.Temp {
		size, err := decl.MaxSizeBytes()
		if err != nil {
			return nil, nil, fmt.Errorf("temp mount %q: %w", name, err)
		}
		mount, releaseMount, err := tempMount(size)
		if err != nil {
			return nil, nil, err
		}
		cleanup = append(cleanup, releaseMount)
		out[name] = mount
	}
	return out, release, nil
}

// tempMount makes a writable mount of up to size bytes, which release
// deletes.
func tempMount(size int64) (_ fs.FS, release func(), err error) {
	dir, err := os.MkdirTemp("", "particle-test-*")
	if err != nil {
		return nil, nil, err
	}
	mount, err := osmount.New(dir)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, nil, err
	}
	release = func() {
		_ = mount.Close()
		_ = os.RemoveAll(dir)
	}
	limited, err := quotafs.New(mount, size)
	if err != nil {
		release()
		return nil, nil, err
	}
	return limited, release, nil
}

// mountOp reads or writes a mount's files for the test. The os.Root
// keeps it, as it does the particle, inside the mount's directory.
func (s *session) mountOp(op, mount, name string, data []byte) (any, error) {
	s.life.Lock()
	dir, err := s.mountDir(mount)
	s.life.Unlock()
	if err != nil {
		return nil, fmt.Errorf("t.%s: %w", op, err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	name = filepath.FromSlash(path.Clean(name))
	switch op {
	case "mounts.write":
		if parent := filepath.Dir(name); parent != "." {
			if err := root.MkdirAll(parent, 0o755); err != nil {
				return nil, fmt.Errorf("t.mounts.write: %w", err)
			}
		}
		if err := root.WriteFile(name, data, 0o644); err != nil {
			return nil, fmt.Errorf("t.mounts.write: %w", err)
		}
		return nil, nil
	case "mounts.read":
		b, err := root.ReadFile(name)
		if err != nil {
			return nil, fmt.Errorf("t.mounts.read: %w", err)
		}
		return b, nil // base64, as JSON
	}
	files := []string{}
	err = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files = append(files, p)
		}
		return err
	})
	return files, err
}
