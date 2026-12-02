package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/ioutil"
	"log"
	"mime"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/adnanh/webhook/internal/hook"
	"github.com/adnanh/webhook/internal/middleware"
	"github.com/adnanh/webhook/internal/pidfile"

	"github.com/fsnotify/fsnotify"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/gorilla/mux"
)

const (
	version = "2.8.3"
)

var (
	ip                 = flag.String("ip", "0.0.0.0", "ip the webhook should serve hooks on")
	port               = flag.Int("port", 9000, "port the webhook should serve hooks on")
	verbose            = flag.Bool("verbose", false, "show verbose output")
	logPath            = flag.String("logfile", "", "send log output to a file; implicitly enables verbose logging")
	debug              = flag.Bool("debug", false, "show debug output")
	noPanic            = flag.Bool("nopanic", false, "do not panic if hooks cannot be loaded when webhook is not running in verbose mode")
	hotReload          = flag.Bool("hotreload", false, "watch hooks file for changes and reload them automatically")
	hooksURLPrefix     = flag.String("urlprefix", "hooks", "url prefix to use for served hooks (protocol://yourserver:port/PREFIX/:hook-id)")
	secure             = flag.Bool("secure", false, "use HTTPS instead of HTTP")
	asTemplate         = flag.Bool("template", false, "parse hooks file as a Go template")
	cert               = flag.String("cert", "cert.pem", "path to the HTTPS certificate pem file")
	key                = flag.String("key", "key.pem", "path to the HTTPS certificate private key pem file")
	justDisplayVersion = flag.Bool("version", false, "display webhook version and quit")
	justListCiphers    = flag.Bool("list-cipher-suites", false, "list available TLS cipher suites")
	tlsMinVersion      = flag.String("tls-min-version", "1.2", "minimum TLS version (1.0, 1.1, 1.2, 1.3)")
	tlsCipherSuites    = flag.String("cipher-suites", "", "comma-separated list of supported TLS cipher suites")
	useXRequestID      = flag.Bool("x-request-id", false, "use X-Request-Id header, if present, as request ID")
	xRequestIDLimit    = flag.Int("x-request-id-limit", 0, "truncate X-Request-Id header to limit; default no limit")
	maxMultipartMem    = flag.Int64("max-multipart-mem", 1<<20, "maximum memory in bytes for parsing multipart form data before disk caching")
	httpMethods        = flag.String("http-methods", "", `set default allowed HTTP methods (ie. "POST"); separate methods with comma`)
	pidPath            = flag.String("pidfile", "", "create PID file at the given path")
	ansibleStateDB     = flag.String("ansible-state-db", "", "SQLite file for the durable Ansible job queue and GitHub deliveries")

	responseHeaders hook.ResponseHeaders
	hooksFiles      hook.HooksFiles

	loadedHooksFromFiles = make(map[string]hook.Hooks)
	hooksMu              sync.RWMutex

	watcher *fsnotify.Watcher
	signals chan os.Signal
	pidFile *pidfile.PIDFile
	setUID  = 0
	setGID  = 0
	socket  = ""
	addr    = ""
)

func matchLoadedHook(id string) *hook.Hook {
	hooksMu.RLock()
	defer hooksMu.RUnlock()
	return matchLoadedHookLocked(id)
}

func matchLoadedHookLocked(id string) *hook.Hook {
	for _, hooks := range loadedHooksFromFiles {
		if hook := hooks.Match(id); hook != nil {
			return hook
		}
	}

	return nil
}

func lenLoadedHooks() int {
	hooksMu.RLock()
	defer hooksMu.RUnlock()
	sum := 0
	for _, hooks := range loadedHooksFromFiles {
		sum += len(hooks)
	}

	return sum
}

func main() {
	flag.Var(&hooksFiles, "hooks", "path to the json file containing defined hooks the webhook should serve, use multiple times to load from different files")
	flag.Var(&responseHeaders, "header", "response header to return, specified in format name=value, use multiple times to set multiple headers")

	// register platform-specific flags
	platformFlags()

	flag.Parse()

	if *justDisplayVersion {
		fmt.Println("webhook version " + version)
		os.Exit(0)
	}

	if *justListCiphers {
		err := writeTLSSupportedCipherStrings(os.Stdout, getTLSMinVersion(*tlsMinVersion))
		if err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	if (setUID != 0 || setGID != 0) && (setUID == 0 || setGID == 0) {
		fmt.Println("error: setuid and setgid options must be used together")
		os.Exit(1)
	}

	if *debug || *logPath != "" {
		*verbose = true
	}

	if len(hooksFiles) == 0 {
		hooksFiles = append(hooksFiles, "hooks.json")
	}

	// logQueue is a queue for log messages encountered during startup. We need
	// to queue the messages so that we can handle any privilege dropping and
	// log file opening prior to writing our first log message.
	var logQueue []string

	// by default the listen address is ip:port (default 0.0.0.0:9000), but
	// this may be modified by trySocketListener
	addr = fmt.Sprintf("%s:%d", *ip, *port)

	ln, err := trySocketListener()
	if err != nil {
		logQueue = append(logQueue, fmt.Sprintf("error listening on socket: %s", err))
		// we'll bail out below
	} else if ln == nil {
		// Open listener early so we can drop privileges.
		ln, err = net.Listen("tcp", addr)
		if err != nil {
			logQueue = append(logQueue, fmt.Sprintf("error listening on port: %s", err))
			// we'll bail out below
		}
	}

	if setUID != 0 {
		err := dropPrivileges(setUID, setGID)
		if err != nil {
			logQueue = append(logQueue, fmt.Sprintf("error dropping privileges: %s", err))
			// we'll bail out below
		}
	}

	if *ansibleStateDB != "" {
		db, err := openAnsibleState(*ansibleStateDB)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Could not open Ansible state database: %v\n", err)
			os.Exit(1)
		}
		ansibleJobs.db = db
		defer db.Close()
	}

	if *logPath != "" {
		file, err := os.OpenFile(*logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o666)
		if err != nil {
			logQueue = append(logQueue, fmt.Sprintf("error opening log file %q: %v", *logPath, err))
			// we'll bail out below
		} else {
			log.SetOutput(file)
		}
	}

	log.SetPrefix("[webhook] ")
	log.SetFlags(log.Ldate | log.Ltime)

	if len(logQueue) != 0 {
		for i := range logQueue {
			log.Println(logQueue[i])
		}

		os.Exit(1)
	}

	if !*verbose {
		log.SetOutput(ioutil.Discard)
	}

	// Create pidfile
	if *pidPath != "" {
		var err error

		pidFile, err = pidfile.New(*pidPath)
		if err != nil {
			log.Fatalf("Error creating pidfile: %v", err)
		}

		defer func() {
			// NOTE(moorereason): my testing shows that this doesn't work with
			// ^C, so we also do a Remove in the signal handler elsewhere.
			if nerr := pidFile.Remove(); nerr != nil {
				log.Print(nerr)
			}
		}()
	}

	log.Println("version " + version + " starting")

	// load and parse hooks
	for _, hooksFilePath := range hooksFiles {
		log.Printf("attempting to load hooks from %s\n", hooksFilePath)

		newHooks := hook.Hooks{}

		err := newHooks.LoadFromFile(hooksFilePath, *asTemplate)

		if err != nil {
			log.Printf("couldn't load hooks from file! %+v\n", err)
		} else {
			if err := validateGitHubHooks(hooksFilePath, newHooks); err != nil {
				log.SetOutput(os.Stderr)
				log.Fatal(err)
			}
			log.Printf("found %d hook(s) in file\n", len(newHooks))

			for _, hook := range newHooks {
				if matchLoadedHook(hook.ID) != nil {
					log.Fatalf("error: hook with the id %s has already been loaded!\nplease check your hooks file for duplicate hooks ids!\n", hook.ID)
				}
				log.Printf("\tloaded: %s\n", hook.ID)
			}

			loadedHooksFromFiles[hooksFilePath] = newHooks
		}
	}

	newHooksFiles := hooksFiles[:0]
	for _, filePath := range hooksFiles {
		if _, ok := loadedHooksFromFiles[filePath]; ok {
			newHooksFiles = append(newHooksFiles, filePath)
		}
	}

	hooksFiles = newHooksFiles

	if !*verbose && !*noPanic && lenLoadedHooks() == 0 {
		log.SetOutput(os.Stdout)
		log.Fatalln("couldn't load any hooks from file!\naborting webhook execution since the -verbose flag is set to false.\nIf, for some reason, you want webhook to start without the hooks, either use -verbose flag, or -nopanic")
	}

	if *hotReload {
		var err error

		watcher, err = fsnotify.NewWatcher()
		if err != nil {
			log.Fatal("error creating file watcher instance\n", err)
		}
		defer watcher.Close()

		for _, hooksFilePath := range hooksFiles {
			// set up file watcher
			log.Printf("setting up file watcher for %s\n", hooksFilePath)

			err = watcher.Add(hooksFilePath)
			if err != nil {
				log.Print("error adding hooks file to the watcher\n", err)
				return
			}
		}
	}

	if err := ansibleJobs.resume(); err != nil {
		fmt.Fprintf(os.Stderr, "Could not resume the Ansible queue: %v\n", err)
		os.Exit(1)
	}
	setupSignals()
	if watcher != nil {
		go watchForFileChange()
	}

	r := mux.NewRouter()

	r.Use(middleware.RequestID(
		middleware.UseXRequestIDHeaderOption(*useXRequestID),
		middleware.XRequestIDLimitOption(*xRequestIDLimit),
	))
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h := matchLoadedHook(hookID(r))
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestHookKey{}, h)))
		})
	})
	r.Use(middleware.NewLogger(loggedRequestURI))
	r.Use(chimiddleware.Recoverer)

	if *debug {
		r.Use(func(next http.Handler) http.Handler {
			dump := middleware.Dumper(log.Writer())(next)
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if isAnsibleRequest(r) {
					next.ServeHTTP(w, r)
					return
				}
				dump.ServeHTTP(w, r)
			})
		})
	}

	// Clean up input
	*httpMethods = strings.ToUpper(strings.ReplaceAll(*httpMethods, " ", ""))

	hooksURL := makeRoutePattern(hooksURLPrefix)

	r.HandleFunc("/", func(w http.ResponseWriter, req *http.Request) {
		for _, responseHeader := range responseHeaders {
			w.Header().Set(responseHeader.Name, responseHeader.Value)
		}

		fmt.Fprint(w, "OK")
	})

	r.HandleFunc(ansibleStatusRoute()+"/{ansibleJobID:[a-f0-9]{32}}", ansibleJobStatus)
	registerAnsibleRequestRoutes(r)
	r.HandleFunc(hooksURL, hookHandler)

	// Create common HTTP server settings
	svr := &http.Server{
		Handler: r,
	}

	// Serve HTTP
	if !*secure {
		log.Printf("serving hooks on http://%s%s", addr, makeHumanPattern(hooksURLPrefix))
		log.Print(svr.Serve(ln))

		return
	}

	// Server HTTPS
	svr.TLSConfig = &tls.Config{
		CipherSuites:             getTLSCipherSuites(*tlsCipherSuites),
		CurvePreferences:         []tls.CurveID{tls.CurveP521, tls.CurveP384, tls.CurveP256},
		MinVersion:               getTLSMinVersion(*tlsMinVersion),
		PreferServerCipherSuites: true,
	}
	svr.TLSNextProto = make(map[string]func(*http.Server, *tls.Conn, http.Handler)) // disable http/2

	log.Printf("serving hooks on https://%s%s", addr, makeHumanPattern(hooksURLPrefix))
	log.Print(svr.ServeTLS(ln, *cert, *key))
}

type requestHookKey struct{}

func requestHook(r *http.Request) *hook.Hook {
	if h, ok := r.Context().Value(requestHookKey{}).(*hook.Hook); ok {
		return h
	}
	return matchLoadedHook(hookID(r))
}

func isAnsibleRequest(r *http.Request) bool {
	h := requestHook(r)
	vars := mux.Vars(r)
	return vars["ansibleJobID"] != "" || vars["ansibleHookID"] != "" || h != nil && h.RunsAnsible()
}

func loggedRequestURI(r *http.Request) string {
	if id := mux.Vars(r)["ansibleHookID"]; id != "" {
		return makeBaseURL(hooksURLPrefix) + "/_ansible/run/" + id
	}
	if isAnsibleRequest(r) {
		path, _, _ := strings.Cut(r.RequestURI, "?")
		return path
	}
	return r.RequestURI
}

func hookHandler(w http.ResponseWriter, r *http.Request) {
	req := &hook.Request{
		ID:         middleware.GetReqID(r.Context()),
		RawRequest: r,
	}

	log.Printf("[%s] incoming HTTP %s request from %s\n", req.ID, r.Method, r.RemoteAddr)

	// TODO: rename this to avoid confusion with Request.ID
	id := hookID(r)

	matchedHook := requestHook(r)
	if matchedHook == nil {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, "Hook not found.")
		return
	}
	modular := mux.Vars(r)["ansibleHookID"] != ""
	if modular != (matchedHook.AnsibleJobs != nil && matchedHook.AnsibleJobs.Request != nil) {
		http.NotFound(w, r)
		return
	}

	var selection ansibleSelection
	var github *hook.GitHubDelivery
	var delivery *githubDelivery
	if matchedHook.AnsibleJobs != nil {
		github = matchedHook.AnsibleJobs.GitHub
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var ok bool
		if modular {
			selection, ok = selectAnsibleRequest(matchedHook, r)
		} else {
			selection, ok = selectAnsibleRun(matchedHook, r)
		}
		if !ok {
			message := "Supply a configured Ansible playbook and target."
			if modular {
				message = "Supply one configured playbook, target, and profile in their Ansible headers."
			}
			http.Error(w, message, http.StatusBadRequest)
			return
		}
		if github == nil && !requireAnsibleToken(w, r, selection.target.SecretEnv) {
			return
		}
		if !selection.target.AllowsPlaybook(selection.playbookAlias) {
			http.Error(w, "Playbook is not allowed for this target.", http.StatusForbidden)
			return
		}
		if modular && !selection.profile.AllowsTarget(selection.targetAlias) {
			http.Error(w, "Profile is not allowed for this target.", http.StatusForbidden)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, ansibleBodyLimit)
	}

	// Check for allowed methods
	var allowedMethod bool

	switch {
	case len(matchedHook.HTTPMethods) != 0:
		for i := range matchedHook.HTTPMethods {
			// TODO(moorereason): refactor config loading and reloading to
			// sanitize these methods once at load time.
			if r.Method == strings.ToUpper(strings.TrimSpace(matchedHook.HTTPMethods[i])) {
				allowedMethod = true
				break
			}
		}
	case *httpMethods != "":
		for _, v := range strings.Split(*httpMethods, ",") {
			if r.Method == v {
				allowedMethod = true
				break
			}
		}
	default:
		allowedMethod = true
	}

	if !allowedMethod {
		w.WriteHeader(http.StatusMethodNotAllowed)
		log.Printf("[%s] HTTP %s method not allowed for hook %q", req.ID, r.Method, id)

		return
	}

	log.Printf("[%s] %s got matched\n", req.ID, id)

	for _, responseHeader := range responseHeaders {
		w.Header().Set(responseHeader.Name, responseHeader.Value)
	}

	var err error

	// set contentType to IncomingPayloadContentType or header value
	req.ContentType = r.Header.Get("Content-Type")
	if len(matchedHook.IncomingPayloadContentType) != 0 {
		req.ContentType = matchedHook.IncomingPayloadContentType
	}
	if modular {
		req.ContentType = "application/json"
	}
	if github != nil {
		mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mediaType != "application/json" {
			http.Error(w, "GitHub deliveries must use application/json.", http.StatusUnsupportedMediaType)
			return
		}
		req.ContentType = mediaType
	}

	isMultipart := strings.HasPrefix(req.ContentType, "multipart/form-data;")

	if !isMultipart {
		req.Body, err = ioutil.ReadAll(r.Body)
		if err != nil {
			var tooLarge *http.MaxBytesError
			if matchedHook.AnsibleJobs != nil && errors.As(err, &tooLarge) {
				http.Error(w, "Ansible request body exceeds 1 MiB.", http.StatusRequestEntityTooLarge)
				return
			}
			if github != nil {
				http.Error(w, "Could not read GitHub delivery.", http.StatusBadRequest)
				return
			}
			if modular {
				http.Error(w, "Could not read Ansible inputs.", http.StatusBadRequest)
				return
			}
			log.Printf("[%s] error reading the request body: %+v\n", req.ID, err)
		}
	}
	if github != nil {
		verified, status := authenticateGitHubDelivery(r, req.Body, github)
		if status != 0 {
			http.Error(w, http.StatusText(status), status)
			return
		}
		delivery = &verified
	}

	req.ParseHeaders(r.Header)
	req.ParseQuery(r.URL.Query())

	switch {
	case modular:
		if len(req.Body) != 0 {
			mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if err != nil || mediaType != "application/json" {
				http.Error(w, "Ansible inputs must use application/json.", http.StatusUnsupportedMediaType)
				return
			}
		}
		definition := matchedHook.AnsibleJobs.Request.Playbooks[selection.playbookAlias]
		inputs, err := readAnsibleInputs(definition, r, req.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		selection.inputJSON, err = json.Marshal(inputs)
		if err != nil {
			http.Error(w, "Could not encode Ansible inputs.", http.StatusBadRequest)
			return
		}
		req.Payload = inputs
	case strings.Contains(req.ContentType, "json"):
		err = req.ParseJSONPayload()
		if err != nil {
			log.Printf("[%s] %s", req.ID, err)
		}

	case strings.Contains(req.ContentType, "x-www-form-urlencoded"):
		err = req.ParseFormPayload()
		if err != nil {
			log.Printf("[%s] %s", req.ID, err)
		}

	case strings.Contains(req.ContentType, "xml"):
		err = req.ParseXMLPayload()
		if err != nil {
			log.Printf("[%s] %s", req.ID, err)
		}

	case isMultipart:
		err = r.ParseMultipartForm(*maxMultipartMem)
		if err != nil {
			var tooLarge *http.MaxBytesError
			if matchedHook.AnsibleJobs != nil && errors.As(err, &tooLarge) {
				http.Error(w, "Ansible request body exceeds 1 MiB.", http.StatusRequestEntityTooLarge)
				return
			}
			msg := fmt.Sprintf("[%s] error parsing multipart form: %+v\n", req.ID, err)
			log.Println(msg)
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, "Error occurred while parsing multipart form.")
			return
		}

		for k, v := range r.MultipartForm.Value {
			log.Printf("[%s] found multipart form value %q", req.ID, k)

			if req.Payload == nil {
				req.Payload = make(map[string]interface{})
			}

			// TODO(moorereason): support duplicate, named values
			req.Payload[k] = v[0]
		}

		for k, v := range r.MultipartForm.File {
			// Force parsing as JSON regardless of Content-Type.
			var parseAsJSON bool
			for _, j := range matchedHook.JSONStringParameters {
				if j.Source == "payload" && j.Name == k {
					parseAsJSON = true
					break
				}
			}

			// TODO(moorereason): we need to support multiple parts
			// with the same name instead of just processing the first
			// one. Will need #215 resolved first.

			// MIME encoding can contain duplicate headers, so check them
			// all.
			if !parseAsJSON && len(v[0].Header["Content-Type"]) > 0 {
				for _, j := range v[0].Header["Content-Type"] {
					if j == "application/json" {
						parseAsJSON = true
						break
					}
				}
			}

			if parseAsJSON {
				log.Printf("[%s] parsing multipart form file %q as JSON\n", req.ID, k)

				f, err := v[0].Open()
				if err != nil {
					msg := fmt.Sprintf("[%s] error parsing multipart form file: %+v\n", req.ID, err)
					log.Println(msg)
					w.WriteHeader(http.StatusInternalServerError)
					fmt.Fprint(w, "Error occurred while parsing multipart form file.")
					return
				}

				decoder := json.NewDecoder(f)
				decoder.UseNumber()

				var part map[string]interface{}
				err = decoder.Decode(&part)
				if err != nil {
					log.Printf("[%s] error parsing JSON payload file: %+v\n", req.ID, err)
				}

				if req.Payload == nil {
					req.Payload = make(map[string]interface{})
				}
				req.Payload[k] = part
			}
		}

	default:
		log.Printf("[%s] error parsing body payload due to unsupported content type header: %s\n", req.ID, req.ContentType)
	}

	// handle hook
	parseErrors := matchedHook.ParseJSONParameters(req)
	for _, err := range parseErrors {
		log.Printf("[%s] error parsing JSON parameters: %s\n", req.ID, err)
	}

	var ok bool

	if matchedHook.TriggerRule == nil {
		ok = true
	} else {
		// Save signature soft failures option in request for evaluators
		req.AllowSignatureErrors = matchedHook.TriggerSignatureSoftFailures

		ok, err = matchedHook.TriggerRule.Evaluate(req)
		if err != nil {
			if !hook.IsParameterNodeError(err) {
				msg := fmt.Sprintf("[%s] error evaluating hook: %s", req.ID, err)
				log.Println(msg)
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprint(w, "Error occurred while evaluating hook rules.")
				return
			}

			log.Printf("[%s] %v", req.ID, err)
		}
	}

	if ok {
		log.Printf("[%s] %s hook triggered successfully\n", req.ID, matchedHook.ID)

		for _, responseHeader := range matchedHook.ResponseHeaders {
			w.Header().Set(responseHeader.Name, responseHeader.Value)
		}

		if matchedHook.AnsibleJobs != nil {
			delete(req.Headers, "Authorization")
			if github != nil {
				delete(req.Headers, "X-Hub-Signature")
				delete(req.Headers, "X-Hub-Signature-256")
			}
			req.RawRequest = &http.Request{Method: r.Method, RemoteAddr: r.RemoteAddr}
			job, duplicate, err := ansibleJobs.submit(matchedHook, req, selection, delivery)
			if err != nil {
				switch {
				case errors.Is(err, errDeliveryConflict):
					http.Error(w, "Delivery ID has a different signed payload.", http.StatusConflict)
				case errors.Is(err, errAnsibleQueueFull):
					http.Error(w, "Ansible job queue is full.", http.StatusServiceUnavailable)
				default:
					log.Printf("[%s] could not create Ansible job: %v", req.ID, err)
					http.Error(w, "Could not create Ansible job.", http.StatusServiceUnavailable)
				}
				return
			}
			w.Header().Set("Location", ansibleStatusRoute()+"/"+job.ID)
			status := http.StatusAccepted
			if duplicate {
				status = http.StatusOK
			}
			writeAnsibleJob(w, status, job)
			return
		}

		if matchedHook.CaptureCommandOutput {
			response, err := handleHook(matchedHook, req)

			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				if matchedHook.CaptureCommandOutputOnError {
					fmt.Fprint(w, response)
				} else {
					w.Header().Set("Content-Type", "text/plain; charset=utf-8")
					fmt.Fprint(w, "Error occurred while executing the hook's command. Please check your logs for more details.")
				}
			} else {
				// Check if a success return code is configured for the hook
				if matchedHook.SuccessHttpResponseCode != 0 {
					writeHttpResponseCode(w, req.ID, matchedHook.ID, matchedHook.SuccessHttpResponseCode)
				}
				fmt.Fprint(w, response)
			}
		} else {
			go handleHook(matchedHook, req)

			// Check if a success return code is configured for the hook
			if matchedHook.SuccessHttpResponseCode != 0 {
				writeHttpResponseCode(w, req.ID, matchedHook.ID, matchedHook.SuccessHttpResponseCode)
			}

			fmt.Fprint(w, matchedHook.ResponseMessage)
		}
		return
	}

	// Check if a return code is configured for the hook
	if matchedHook.TriggerRuleMismatchHttpResponseCode != 0 {
		writeHttpResponseCode(w, req.ID, matchedHook.ID, matchedHook.TriggerRuleMismatchHttpResponseCode)
	} else if matchedHook.AnsibleJobs != nil {
		w.WriteHeader(http.StatusForbidden)
	}

	// if none of the hooks got triggered
	log.Printf("[%s] %s got matched, but didn't get triggered because the trigger rules were not satisfied\n", req.ID, matchedHook.ID)

	fmt.Fprint(w, "Hook rules were not satisfied.")
}

func newHookCommand(ctx context.Context, h *hook.Hook, r *hook.Request, limit string) (*exec.Cmd, error) {
	if h.ExecutePlaybook != "" {
		return newAnsibleCommand(ctx, h, limit, hook.AnsibleProfileOptions{})
	}

	// check the command exists
	var lookpath string
	if filepath.IsAbs(h.ExecuteCommand) || h.CommandWorkingDirectory == "" {
		lookpath = h.ExecuteCommand
	} else {
		lookpath = filepath.Join(h.CommandWorkingDirectory, h.ExecuteCommand)
	}

	cmdPath, err := exec.LookPath(lookpath)
	if err != nil {
		log.Printf("[%s] error in %s", r.ID, err)

		// check if parameters specified in execute-command by mistake
		if strings.IndexByte(h.ExecuteCommand, ' ') != -1 {
			s := strings.Fields(h.ExecuteCommand)[0]
			log.Printf("[%s] use 'pass-arguments-to-command' to specify args for '%s'", r.ID, s)
		}

		return nil, err
	}

	cmd := exec.Command(cmdPath)
	args, errors := h.ExtractCommandArguments(r)
	cmd.Args = args
	for _, err := range errors {
		log.Printf("[%s] error extracting command arguments: %s\n", r.ID, err)
	}
	return cmd, nil
}

func newAnsibleCommand(ctx context.Context, h *hook.Hook, limit string, options hook.AnsibleProfileOptions) (*exec.Cmd, error) {
	var args []string
	if h.AnsibleInventory != "" {
		args = append(args, "--inventory="+h.AnsibleInventory)
	}
	if limit != "" {
		args = append(args, "--limit="+limit)
	}
	if options.Check {
		args = append(args, "--check")
	}
	if len(options.Tags) != 0 {
		args = append(args, "--tags="+strings.Join(options.Tags, ","))
	}
	if len(options.SkipTags) != 0 {
		args = append(args, "--skip-tags="+strings.Join(options.SkipTags, ","))
	}
	if options.Forks > 0 {
		args = append(args, "--forks="+strconv.Itoa(options.Forks))
	}
	args = append(args, "--", h.ExecutePlaybook)
	cmd := exec.CommandContext(ctx, "ansible-playbook", args...)
	if cmd.Err != nil {
		return nil, cmd.Err
	}
	configureAnsibleProcess(cmd)
	return cmd, nil
}

func handleHook(h *hook.Hook, r *hook.Request) (string, error) {
	return runHook(context.Background(), h, r, "")
}

func runHook(ctx context.Context, h *hook.Hook, r *hook.Request, limit string) (string, error) {
	usesAnsible := h.RunsAnsible()
	cmd, err := newHookCommand(ctx, h, r, limit)
	if err != nil {
		if usesAnsible && h.AnsibleJobs == nil {
			log.Printf("[%s] could not start Ansible hook %q", r.ID, h.ID)
		}
		return "", err
	}
	return runHookCommand(cmd, h, r.ID, collectHookInputs(h, r), ansibleSecretEnv(h.AnsibleJobs))
}

type hookInputs struct {
	Env         []string
	Files       []hook.FileParameter
	RequestJSON []byte
}

func collectHookInputs(h *hook.Hook, r *hook.Request) hookInputs {
	envs, errors := h.ExtractCommandArgumentsForEnv(r)

	for _, err := range errors {
		log.Printf("[%s] error extracting command arguments for environment: %s\n", r.ID, err)
	}

	files, errors := h.ExtractCommandArgumentsForFile(r)

	for _, err := range errors {
		log.Printf("[%s] error extracting command arguments for file: %s\n", r.ID, err)
	}

	return hookInputs{Env: envs, Files: files}
}

func runHookCommand(cmd *exec.Cmd, h *hook.Hook, requestID string, inputs hookInputs, secretEnv []string) (string, error) {
	usesAnsible := h.RunsAnsible()
	started := time.Now()
	cmd.Dir = h.CommandWorkingDirectory
	if inputs.RequestJSON != nil {
		file, err := os.CreateTemp("", "ansible-webhook-inputs-*.json")
		if err != nil {
			return "", err
		}
		defer os.Remove(file.Name())
		_, writeErr := file.Write(inputs.RequestJSON)
		closeErr := file.Close()
		if err := errors.Join(writeErr, closeErr); err != nil {
			return "", err
		}
		path, err := filepath.Abs(file.Name())
		if err != nil {
			return "", err
		}
		inputs.Env = append(inputs.Env, "HOOK_INPUTS_FILE="+path)
	}

	for _, file := range inputs.Files {
		tmpfile, err := ioutil.TempFile(h.CommandWorkingDirectory, file.EnvName)
		if err != nil {
			log.Printf("[%s] error creating temp file [%s]", requestID, err)
			continue
		}
		defer func() {
			if err := os.Remove(tmpfile.Name()); err != nil {
				log.Printf("[%s] could not remove hook temporary file", requestID)
			}
		}()
		if _, err := tmpfile.Write(file.Data); err != nil {
			tmpfile.Close()
			log.Printf("[%s] error writing file %s [%s]", requestID, tmpfile.Name(), err)
			continue
		}
		if err := tmpfile.Close(); err != nil {
			log.Printf("[%s] error closing file %s [%s]", requestID, tmpfile.Name(), err)
			continue
		}

		name, err := filepath.Abs(tmpfile.Name())
		if err != nil {
			log.Printf("[%s] could not resolve hook temporary file path", requestID)
			continue
		}
		inputs.Env = append(inputs.Env, file.EnvName+"="+name)
	}

	processEnv := os.Environ()
	if usesAnsible {
		processEnv = ansibleProcessEnvironment(processEnv, secretEnv)
	}
	cmd.Env = append(processEnv, inputs.Env...)

	if usesAnsible {
		var out []byte
		var err error
		if h.AnsibleJobs == nil && h.CaptureCommandOutput {
			out, err = cmd.CombinedOutput()
		} else {
			err = cmd.Run()
		}
		if h.AnsibleJobs == nil {
			exitCode := -1
			if cmd.ProcessState != nil {
				exitCode = cmd.ProcessState.ExitCode()
			}
			log.Printf("[%s] Ansible hook %q exit_code=%d duration=%s", requestID, h.ID, exitCode, time.Since(started))
		}
		return string(out), err
	}

	log.Printf("[%s] executing %s (%s) with arguments %q and environment %s using %s as cwd\n", requestID, cmd.Args[0], cmd.Path, cmd.Args, inputs.Env, cmd.Dir)

	out, err := cmd.CombinedOutput()

	log.Printf("[%s] command output: %s\n", requestID, out)

	if err != nil {
		log.Printf("[%s] error occurred: %+v\n", requestID, err)
	}

	log.Printf("[%s] finished handling %s\n", requestID, h.ID)

	return string(out), err
}

func writeHttpResponseCode(w http.ResponseWriter, rid, hookId string, responseCode int) {
	// Check if the given return code is supported by the http package
	// by testing if there is a StatusText for this code.
	if len(http.StatusText(responseCode)) > 0 {
		w.WriteHeader(responseCode)
	} else {
		log.Printf("[%s] %s got matched, but the configured return code %d is unknown - defaulting to 200\n", rid, hookId, responseCode)
	}
}

func reloadHooks(hooksFilePath string) {
	hooksInFile := hook.Hooks{}

	// parse and swap
	log.Printf("attempting to reload hooks from %s\n", hooksFilePath)

	err := hooksInFile.LoadFromFile(hooksFilePath, *asTemplate)

	if err != nil {
		log.Printf("couldn't load hooks from file! %+v\n", err)
	} else {
		hooksMu.Lock()
		defer hooksMu.Unlock()
		if _, loaded := loadedHooksFromFiles[hooksFilePath]; !loaded {
			return
		}
		if err := validateGitHubHooks(hooksFilePath, hooksInFile); err != nil {
			log.Printf("Could not reload hooks: %v", err)
			return
		}
		seenHooksIds := make(map[string]bool)

		log.Printf("found %d hook(s) in file\n", len(hooksInFile))

		for _, hook := range hooksInFile {
			wasHookIDAlreadyLoaded := false

			for _, loadedHook := range loadedHooksFromFiles[hooksFilePath] {
				if loadedHook.ID == hook.ID {
					wasHookIDAlreadyLoaded = true
					break
				}
			}

			if (matchLoadedHookLocked(hook.ID) != nil && !wasHookIDAlreadyLoaded) || seenHooksIds[hook.ID] {
				log.Printf("error: hook with the id %s has already been loaded!\nplease check your hooks file for duplicate hooks ids!", hook.ID)
				log.Println("reverting hooks back to the previous configuration")
				return
			}

			seenHooksIds[hook.ID] = true
			log.Printf("\tloaded: %s\n", hook.ID)
		}

		loadedHooksFromFiles[hooksFilePath] = hooksInFile
	}
}

func reloadAllHooks() {
	hooksMu.RLock()
	files := append(hook.HooksFiles(nil), hooksFiles...)
	hooksMu.RUnlock()
	for _, hooksFilePath := range files {
		reloadHooks(hooksFilePath)
	}
}

func removeHooks(hooksFilePath string) {
	hooksMu.Lock()
	for _, hook := range loadedHooksFromFiles[hooksFilePath] {
		log.Printf("\tremoving: %s\n", hook.ID)
	}

	newHooksFiles := hooksFiles[:0]
	for _, filePath := range hooksFiles {
		if filePath != hooksFilePath {
			newHooksFiles = append(newHooksFiles, filePath)
		}
	}

	hooksFiles = newHooksFiles

	removedHooksCount := len(loadedHooksFromFiles[hooksFilePath])

	delete(loadedHooksFromFiles, hooksFilePath)
	hooksMu.Unlock()

	log.Printf("removed %d hook(s) that were loaded from file %s\n", removedHooksCount, hooksFilePath)

	if !*verbose && !*noPanic && lenLoadedHooks() == 0 {
		log.SetOutput(os.Stdout)
		log.Fatalln("couldn't load any hooks from file!\naborting webhook execution since the -verbose flag is set to false.\nIf, for some reason, you want webhook to run without the hooks, either use -verbose flag, or -nopanic")
	}
}

func watchForFileChange() {
	for {
		select {
		case event := <-(*watcher).Events:
			if event.Op&fsnotify.Write == fsnotify.Write {
				log.Printf("hooks file %s modified\n", event.Name)
				reloadHooks(event.Name)
			} else if event.Op&fsnotify.Remove == fsnotify.Remove {
				if _, err := os.Stat(event.Name); os.IsNotExist(err) {
					log.Printf("hooks file %s removed, no longer watching this file for changes, removing hooks that were loaded from it\n", event.Name)
					(*watcher).Remove(event.Name)
					removeHooks(event.Name)
				}
			} else if event.Op&fsnotify.Rename == fsnotify.Rename {
				time.Sleep(100 * time.Millisecond)
				if _, err := os.Stat(event.Name); os.IsNotExist(err) {
					// file was removed
					log.Printf("hooks file %s removed, no longer watching this file for changes, and removing hooks that were loaded from it\n", event.Name)
					(*watcher).Remove(event.Name)
					removeHooks(event.Name)
				} else {
					// file was overwritten
					log.Printf("hooks file %s overwritten\n", event.Name)
					reloadHooks(event.Name)
					(*watcher).Remove(event.Name)
					(*watcher).Add(event.Name)
				}
			}
		case err := <-(*watcher).Errors:
			log.Println("watcher error:", err)
		}
	}
}

// valuesToMap converts map[string][]string to a map[string]string object
func valuesToMap(values map[string][]string) map[string]interface{} {
	ret := make(map[string]interface{})

	for key, value := range values {
		if len(value) > 0 {
			ret[key] = value[0]
		}
	}

	return ret
}

// makeRoutePattern builds a pattern matching URL for the mux.
func makeRoutePattern(prefix *string) string {
	return makeBaseURL(prefix) + "/{id:.*}"
}

// makeHumanPattern builds a human-friendly URL for display.
func makeHumanPattern(prefix *string) string {
	return makeBaseURL(prefix) + "/{id}"
}

// makeBaseURL creates the base URL before any mux pattern matching.
func makeBaseURL(prefix *string) string {
	if prefix == nil || *prefix == "" {
		return ""
	}

	return "/" + *prefix
}
