package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"ai-inference-mesh/internal/catalogui"
	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/discovery"
	"ai-inference-mesh/internal/enrollment"
	"ai-inference-mesh/internal/meshregistry"
	"ai-inference-mesh/internal/telemetry"
	"ai-inference-mesh/internal/wgservice"
)

const ownerSettingsFile = "portal-owner.json"

var errPeerIP = errors.New("enter a peer IP address assigned to this laptop")
var errWireGuardIP = errors.New("start WireGuard and enter this laptop's private tunnel IPv4 address")

type ownerSettings struct {
	PendingDirectory    cluster.WireGuardDirectory `json:",omitzero"`
	PublicDirectoryURL  string                     `json:"public_directory_url,omitempty"`
	PublicDirectorySet  bool                       `json:"public_directory_set,omitempty"`
	ManagedTunnel       bool                       `json:",omitempty"`
	Name, Mode, IP      string
	Runtime             string `json:"runtime,omitempty"`
	DiskMiB, WeightsMiB int64
	CPUThreads          int
	DiscoveryPort       int
	EnrollmentPort      int
	QUICPort            int
	Stopped             bool                       `json:",omitempty"`
	WireGuard           bool                       `json:",omitempty"`
	WireGuardGrantDays  int                        `json:"wireguard_grant_days,omitempty"`
	Directory           cluster.WireGuardDirectory `json:",omitzero"`
}

type devicePortal struct {
	sharedService                       *sharedDesktop
	shared                              bool
	discoveryURLOverride                bool
	saveMu                              sync.Mutex
	profileRoot                         string
	publicDirectory                     *meshregistry.Client
	publicListingMu                     sync.Mutex
	publicJoinMu                        sync.Mutex
	publicJoinIssuer                    *enrollment.Issuer
	approvalIssuer                      *enrollment.Issuer
	approvalOps                         sync.Mutex
	approvals                           *approvalInbox
	canJoinPublic                       bool
	publicListingWake                   chan struct{}
	ownerCompanion, tunnelError         string
	provisioning                        bool
	ctx                                 context.Context
	dir, token                          string
	metrics, metricsHost                string
	runtimeOptions                      catalogui.RuntimeOptions
	stageRuntime                        installedRuntime
	discoveryPort, enrollPort, peerPort int
	pages                               joinedCatalog
	mu                                  sync.Mutex
	owner                               *ownerSettings
	admin                               localAdmin
	starting, stopping                  bool
	waitingForTunnel                    bool
	startError                          string
	members                             http.Handler
	done                                chan struct{}
	stopOwner                           context.CancelFunc
	managed                             *managedClusters
	managedUnavailable                  bool
	joinOnly                            bool
	serveRelay                          bool
	nodeLogs                            *telemetry.NodeLogs
	stageHistory                        *stageHistorySource
	readPeerLogs                        func(context.Context, string) ([]telemetry.NodeLogEntry, error)
	controlPeerServing                  func(context.Context, string, bool) error
}

func runDevicePortal(args []string) error {
	flags := flag.NewFlagSet("mesh portal", flag.ContinueOnError)
	dir := flags.String("dir", "", "local Mesh state directory (defaults to device under MESH_DATA_DIR or the platform data directory)")
	listen := flags.String("listen", "127.0.0.1:8086", "local Mesh app address (automatic fallback unless explicitly set)")
	openBrowser := flags.Bool("open-browser", false, "open the dashboard in the default browser on Windows")
	publicDirectoryURL := flags.String("public-directory", os.Getenv("MESH_PUBLIC_DIRECTORY_URL"), "HTTPS URL of the public mesh directory")
	printPort := flags.Bool("print-port", false, "print the bound local portal port to stdout")
	metrics := flags.String("metrics-listen", os.Getenv("MESH_PORTAL_METRICS_LISTEN"), "optional loopback listener for local Prometheus metrics")
	metricsHost := flags.String("metrics-host", os.Getenv("MESH_PORTAL_METRICS_HOST"), "optional additional hostname accepted by the loopback metrics listener")
	launcher := flags.String("managed-launcher", "", "path to the saved-cluster launcher (automatically discovered from the checkout for the default device)")
	flags.String("llama-server", "", "deprecated compatibility option")
	source := runtimeSourceFlag(flags)
	backend := flags.String("runtime", "auto", "local worker runtime: auto, mlx, or llama.cpp")
	python := flags.String("mlx-python", "", "override the installed stage worker Python")
	mlxScript := flags.String("mlx-worker", "", "override the installed stage worker script")
	flags.String("models-dir", "", "deprecated compatibility option")
	wan := flags.Bool("wan", false, "use the invite's bootstrap peers as public relays when joining")
	serveRelay := flags.Bool("serve-relay", false, "relay traffic for enrolled peers while owning the cluster")
	dhtPort := flags.Int("discovery-port", 41002, "owner's peer discovery TCP port")
	enrollPort := flags.Int("enroll-port", 8094, "owner's peer enrollment HTTPS port")
	peerPort := flags.Int("peer-port", 0, "owner's libp2p QUIC port; zero selects an available port")
	containerPeer := flags.String("container-peer", "", "Docker host LAN IPv4 and published UDP port for joining a cluster from a container")
	wireGuardCompanion := flags.String("wireguard-companion", "", "absolute path to the locally installed Mesh WireGuard companion")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || *dhtPort < 1 || *dhtPort > 65535 ||
		*enrollPort < 1 || *enrollPort > 65535 || *dhtPort == *enrollPort || *peerPort < 0 || *peerPort > 65535 {
		return errors.New("provide valid distinct discovery and enrollment ports and a valid QUIC port")
	}
	var containerQUIC string
	var containerPort int
	if *containerPeer != "" {
		ip, port, err := net.SplitHostPort(*containerPeer)
		parsedIP := net.ParseIP(ip)
		containerPort, _ = strconv.Atoi(port)
		if err != nil || parsedIP.To4() == nil || !parsedIP.IsGlobalUnicast() || containerPort < 1 || containerPort > 65535 || *wan || *launcher != "" {
			return errors.New("-container-peer requires the Docker host's LAN IPv4 and UDP port in LAN worker mode, for example 192.168.1.20:41003")
		}
		containerQUIC = fmt.Sprintf("/ip4/%s/udp/%d/quic-v1", parsedIP.String(), containerPort)
	}
	defaultDevice := *dir == ""
	if defaultDevice {
		root, err := meshDataRoot()
		if err != nil {
			return fmt.Errorf("locate Mesh data (set MESH_DATA_DIR or -dir): %w", err)
		}
		*dir = filepath.Join(root, "device")
		if os.Getenv("MESH_DATA_DIR") == "" {
			if _, err := os.Stat(*dir); errors.Is(err, os.ErrNotExist) {
				if prior, err := os.Stat("mesh-device"); err == nil && prior.IsDir() {
					return errors.New("existing state found in ./mesh-device; pass -dir ./mesh-device to reopen it or move it to the new data directory")
				}
			}
		}
	}

	directoryOverride := strings.TrimSpace(*publicDirectoryURL) != ""
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "public-directory" {
			directoryOverride = true
		}
	})
	configuredDirectory := defaultPublicDirectoryURL
	if directoryOverride {
		configuredDirectory = *publicDirectoryURL
	}
	publicDirectory, err := loadPublicDirectory(*dir, configuredDirectory, directoryOverride)
	if err != nil {
		if directoryOverride {
			return fmt.Errorf("public mesh directory: %w", err)
		}
		log.Printf("Public mesh discovery disabled: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, nodeLogs, stopLogs := telemetry.CaptureNodeLogs(ctx)
	defer stopLogs()
	lock, err := portalLock(ctx, *dir, ".device-portal.lock")
	if err != nil {
		return fmt.Errorf("lock local Mesh state: %w", err)
	}
	defer lock.Close()

	// Bind before starting workers or changing the saved device profile.
	var listener net.Listener
	label := "Mesh portal"
	if containerQUIC != "" {
		label = "Mesh container portal"
		listener, err = net.Listen("tcp", *listen)
	} else {
		automatic := true
		flags.Visit(func(f *flag.Flag) {
			if f.Name == "listen" {
				automatic = false
			}
		})
		listener, err = listenLoopback(*listen, automatic)
	}
	if err != nil {
		return err
	}
	defer listener.Close()
	loadAdmin := loadPortalAdmin
	if containerQUIC != "" {
		loadAdmin = loadLocalAdmin
	}
	admin, err := loadAdmin(*dir)
	if err != nil {
		return err
	}
	runtimes, err := readRuntimes()
	if err != nil {
		return err
	}
	rt, err := runtimes.withInstaller(*backend, *source)
	if err != nil {
		return err
	}
	if *python != "" || *mlxScript != "" {
		if rt.installer != nil {
			return errors.New("runtime installation cannot be combined with worker path overrides")
		}
		rt.fallback = nil
	}
	if *python != "" {
		rt.Python = *python
	}
	if *mlxScript != "" {
		rt.Script = *mlxScript
	}
	var managed *managedClusters
	var managedUnavailable bool
	script := *launcher
	if script == "" && defaultDevice && containerQUIC == "" && runtime.GOOS != "windows" {
		if info, err := os.Stat(defaultManagedLauncher); err == nil && info.Mode().IsRegular() {
			script = defaultManagedLauncher
		}
	}
	if script != "" {
		managed, err = openManagedClusters(ctx, rt.Python, script)
		if err != nil {
			managedUnavailable = true
			log.Printf("saved clusters unavailable: %v", err)
		} else {
			defer managed.close()
		}
	}

	options := runtimeOptions(ctx, rt)
	switcher := &meshSwitcher{ctx: ctx, root: *dir}
	inbox := &approvalInbox{}
	switcher.makePortal = func(ctx context.Context, profile string) *devicePortal {
		d := &devicePortal{approvals: inbox, publicDirectory: publicDirectory, publicListingWake: make(chan struct{}, 1), ownerCompanion: *wireGuardCompanion, ctx: ctx, dir: profile, profileRoot: *dir, managed: managed, managedUnavailable: managedUnavailable, token: rand.Text(), stageRuntime: rt, metrics: *metrics, metricsHost: *metricsHost,
			discoveryPort: *dhtPort, enrollPort: *enrollPort, peerPort: *peerPort, admin: admin,
			joinOnly: containerQUIC != "", serveRelay: *serveRelay, nodeLogs: nodeLogs}
		d.runtimeOptions = options
		d.discoveryURLOverride = directoryOverride
		return d
	}
	switcher.open = func(d *devicePortal) (http.Handler, func(), error) {
		ctx := d.ctx
		var err error
		cleanup := func() {}
		var join, manualJoin http.Handler
		if d.owner == nil {
			var tunnel *wgservice.Companion
			if !d.joinOnly && !d.shared {
				tunnel, err = wgservice.Open(*wireGuardCompanion)
				if err != nil {
					return nil, nil, fmt.Errorf("open WireGuard companion: %w", err)
				}
			}
			d.canJoinPublic = tunnel != nil
			var closeJoin func()
			var clusterID string
			if filepath.Dir(d.dir) == filepath.Join(d.root(), "memberships") {
				clusterID = filepath.Base(d.dir)
			}
			join, closeJoin, err = openJoin(ctx, joinOptions{dir: d.joinState(), clusterID: clusterID, connected: d.pages.attach, wan: *wan, stageRuntime: d.stageRuntime, runtimeOptions: d.runtimeOptions,
				advertiseQUIC: containerQUIC, quicPort: containerPort, metrics: d.metrics, metricsHost: d.metricsHost, tunnel: tunnel})
			if err != nil {
				return nil, nil, err
			}
			cleanup = closeJoin
			manualJoin = catalogui.JoinPortal(d.joinState())
		}

		return d.routes(join, manualJoin), cleanup, nil
	}
	if err := switcher.restore(containerQUIC != ""); err != nil {
		return err
	}
	defer func() { switcher.mu.Lock(); defer switcher.mu.Unlock(); switcher.close() }()
	if containerQUIC == "" {
		go switcher.watchApprovals(ctx, inbox)
	}
	if *openBrowser && containerQUIC == "" {
		openWindowsDashboard(listener.Addr().String())
	}
	if *printPort {
		fmt.Println(listener.Addr().(*net.TCPAddr).Port)
	}
	return serveBoundHTTP(ctx, listener, label, "/", switcher, nil)
}

func (d *devicePortal) author() string    { return filepath.Join(d.dir, "owner") }
func (d *devicePortal) joinState() string { return filepath.Join(d.dir, "joined") }

// hasJoin detects an active, pending, or manually imported membership in this state.
func (d *devicePortal) hasJoin() (bool, error) {
	for _, file := range []string{"enrollment.json", cluster.DescriptorFile} {
		if _, err := os.Stat(filepath.Join(d.joinState(), file)); err == nil {
			return true, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	return false, nil
}

func renderCreatePage(w http.ResponseWriter, r *http.Request, status int, view catalogui.CreateView) {
	view.Navigation = catalogui.PortalNavigation(r.Context(), "Mesh settings")
	catalogui.RenderCreate(w, status, view)
}

func (d *devicePortal) createPage(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	view := catalogui.CreateView{Token: d.token, Mode: "private", DetectedIP: defaultPeerIP(), EnrollmentPort: d.enrollPort,
		PublicDirectoryURL: d.publicDirectory.ShareURL()}
	view.SetResources(enrollment.WorkerResources{DiskMiB: 32768})
	view.Resources.Runtimes = d.runtimeOptions
	if d.owner != nil {
		view = d.ownerSettingsView(*d.owner)
		view.ResourceSaved = r.URL.Query().Get("resources") == "saved"
		view.DirectorySaved = r.URL.Query().Get("directory") == "saved"
		view.PublicDirectorySaved = r.URL.Query().Get("discovery") == "saved"
		view.GrantPolicySaved = r.URL.Query().Get("grant_policy") == "saved"
		view.EnrollmentPortSaved = r.URL.Query().Get("enrollment_port") == "saved"
	} else {
		view.Managed = d.managed != nil
		joined, err := d.hasJoin()
		if err != nil || joined {
			view.Joined, view.Error = true, "This workspace already has a mesh profile. Open Mesh home to use it."
			renderCreatePage(w, r, http.StatusConflict, view)
			return
		}
	}
	renderCreatePage(w, r, http.StatusOK, view)
}

func (d *devicePortal) ownerSettingsView(settings ownerSettings) catalogui.CreateView {
	view := catalogui.CreateView{Saved: true, Token: d.token, Starting: d.starting || d.stopping,
		Name: settings.Name, DetectedIP: defaultPeerIP(), Error: d.startError, WireGuard: settings.WireGuard, Directory: settings.Directory,
		PublicDirectoryURL: d.ownerPublicDirectory(&settings).ShareURL()}
	if !settings.Directory.Configured() {
		view.Directory = settings.PendingDirectory
	}
	if settings.WireGuard {
		view.WireGuardIP = settings.IP
	} else if settings.IP != view.DetectedIP && ipCanBind(net.ParseIP(settings.IP)) {
		view.IP = settings.IP
	}
	view.ManagedTunnel = settings.ManagedTunnel
	view.EnrollmentPort = settings.EnrollmentPort
	if view.EnrollmentPort == 0 {
		view.EnrollmentPort = d.enrollPort
	}
	view.GrantDays = enrollment.WireGuardGrantDays(settings.WireGuardGrantDays)
	view.MaxGrantDays = enrollment.MaxWireGuardGrantDays
	if settings.ManagedTunnel {
		if d.tunnelError != "" {
			view.Error = d.tunnelError
		}
		if l, e := readOwnerLease(d.managedDir()); e == nil {
			view.GrantExpiry = time.Unix(l.Expires, 0).Local().Format(time.RFC1123)
			view.GrantExpired = l.Expires <= time.Now().Unix()
		}
	} else if runtime.GOOS == "darwin" {
		if home, err := os.UserHomeDir(); err == nil {
			showHomeGrant(&view, filepath.Join(home, "Library", "Application Support", "Mesh WireGuard"))
		}
	}
	if ip := net.ParseIP(view.WireGuardIP); ip != nil {
		view.TunnelBound = ipCanBind(ip)
	}
	view.SetResources(enrollment.WorkerResources{DiskMiB: settings.DiskMiB, WeightsMiB: settings.WeightsMiB, CPUThreads: settings.CPUThreads, Runtime: settings.Runtime})
	view.Resources.Runtimes = d.runtimeOptions
	return view
}

func (d *devicePortal) create(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	if err := r.ParseForm(); err != nil || subtle.ConstantTimeCompare([]byte(r.PostForm.Get("token")), []byte(d.token)) != 1 {
		http.Error(w, "Invalid mesh setup form", http.StatusForbidden)
		return
	}

	if r.PostForm.Get("action") == "public-directory" {
		d.updateOwnerPublicDirectory(w, r)
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.provisioning {
		http.Error(w, "WireGuard setup is already running", http.StatusConflict)
		return
	}
	automatic := r.PostForm.Get("network") == "managed"
	if d.owner != nil {
		switch r.PostForm.Get("action") {
		case "enrollment-port":
			d.updateOwnerEnrollmentPort(w, r)
			return
		case "resources":
			d.updateOwnerResources(w, r)
			return
		case "grant-policy":
			d.updateOwnerGrantPolicy(w, r)
			return
		case "directory":
			if d.owner.ManagedTunnel {
				http.Error(w, "Switch to manual networking before editing the managed directory", http.StatusConflict)
				return
			}
			d.updateOwnerDirectory(w, r)
			return
		}
		if !d.starting && !d.stopping {
			previous := *d.owner
			settings := *d.owner
			if automatic {
				if !settings.Directory.Configured() {
					settings.Directory = settings.PendingDirectory
					if r.PostForm.Has("directory_primary") {
						settings.Directory.PrimaryURL = strings.TrimSpace(r.PostForm.Get("directory_primary"))
					}
				}
				if err := d.provision(r.Context(), &settings); err != nil {
					view := d.ownerSettingsView(previous)
					view.Error = err.Error()
					view.Directory.PrimaryURL = settings.Directory.PrimaryURL
					view.ManagedTunnel = true
					renderCreatePage(w, r, http.StatusUnprocessableEntity, view)
					return
				}
				settings.PendingDirectory = cluster.WireGuardDirectory{}
				d.tunnelError = ""
			} else if r.PostForm.Has("ip") {
				view := d.ownerSettingsView(settings)
				view.IP = strings.TrimSpace(r.PostForm.Get("ip"))
				if r.PostForm.Has("wireguard_ip") {
					view.WireGuardIP = strings.TrimSpace(r.PostForm.Get("wireguard_ip"))
				}
				if r.PostForm.Has("network") {
					view.WireGuard = r.PostForm.Get("network") == "wireguard"
				}
				if !settings.Directory.Configured() && r.PostForm.Has("directory_primary") {
					view.Directory.PrimaryURL = strings.TrimSpace(r.PostForm.Get("directory_primary"))
					if view.WireGuard && view.Directory.Configured() {
						view.Error = "Choose automatic setup or add the public key in Advanced settings before using an existing tunnel."
						renderCreatePage(w, r, http.StatusUnprocessableEntity, view)
						return
					}
					if err := settings.setDirectory(view.Directory); err != nil {
						view.Error = err.Error()
						renderCreatePage(w, r, http.StatusUnprocessableEntity, view)
						return
					}
				}
				ip, err := selectedNetworkIP(view)
				if err != nil {
					view.Error, view.PeerIPError = err.Error(), true
					renderCreatePage(w, r, http.StatusUnprocessableEntity, view)
					return
				}
				settings.IP, settings.WireGuard = ip, view.WireGuard
				settings.ManagedTunnel = false
			}
			networkChanged := settings.IP != previous.IP || settings.WireGuard != previous.WireGuard || settings.ManagedTunnel != previous.ManagedTunnel || settings.Directory != previous.Directory
			if networkChanged || settings.Stopped || settings.PendingDirectory != previous.PendingDirectory {
				settings.Stopped = false
				if err := writeOwnerSettings(d.author(), settings); err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				d.owner = &settings
			}
			if d.members == nil {
				d.startOwner()
			} else if networkChanged {
				d.starting = true
				d.stopOwner()
			}
		}
		http.Redirect(w, r, "/create", http.StatusSeeOther)
		return
	}
	if joined, err := d.hasJoin(); err != nil || joined {
		http.Error(w, "This workspace already has a mesh profile", http.StatusConflict)
		return
	}
	view := catalogui.CreateView{Token: d.token, Name: strings.TrimSpace(r.PostForm.Get("name")), Mode: r.PostForm.Get("mode"),
		IP: strings.TrimSpace(r.PostForm.Get("ip")), WireGuardIP: strings.TrimSpace(r.PostForm.Get("wireguard_ip")),
		DetectedIP: defaultPeerIP(), WireGuard: r.PostForm.Get("network") == "wireguard", Directory: catalogui.DirectoryForm(r.PostForm),
		PublicDirectoryURL: strings.TrimSpace(r.PostForm.Get("public_directory_url"))}
	view.ManagedTunnel = automatic
	view.Resources.Runtimes = d.runtimeOptions
	resources, err := view.ReadResources(r.PostForm)
	var publicDirectoryURL string
	if err == nil {
		publicDirectoryURL, err = parseOwnerPublicDirectory(view.PublicDirectoryURL)
	}
	view.EnrollmentPort = d.enrollPort
	if err == nil && r.PostForm.Get("enrollment_port") != "" {
		view.EnrollmentPort, err = parseEnrollmentPort(r.PostForm.Get("enrollment_port"), d.discoveryPort)
	}
	var settings ownerSettings
	if err == nil {
		if automatic {
			if view.Name == "" || len(view.Name) > 80 || (view.Mode != "public" && view.Mode != "private") {
				err = errors.New("Enter a cluster name and choose who can join.")
			} else {
				settings = ownerSettings{Directory: cluster.WireGuardDirectory{PrimaryURL: view.Directory.PrimaryURL, BackupURL: view.Directory.BackupURL}, Name: view.Name, Mode: view.Mode, DiskMiB: resources.DiskMiB, WeightsMiB: resources.WeightsMiB, CPUThreads: resources.CPUThreads, Runtime: resources.Runtime}
				err = d.provision(r.Context(), &settings)
			}
		} else {
			settings, err = parseOwnerSettings(view, resources)
		}
	}
	if err == nil {
		settings.DiscoveryPort, settings.EnrollmentPort, settings.QUICPort = d.discoveryPort, view.EnrollmentPort, d.peerPort
		settings.PublicDirectoryURL, settings.PublicDirectorySet = publicDirectoryURL, r.PostForm.Has("public_directory_url")
		err = d.saveOwner(settings)
	}
	if err != nil {
		view.Error = err.Error()
		view.PeerIPError = errors.Is(err, errPeerIP) || errors.Is(err, errWireGuardIP)
		renderCreatePage(w, r, http.StatusUnprocessableEntity, view)
		return
	}
	d.owner = &settings
	d.startOwner()
	http.Redirect(w, r, "/create", http.StatusSeeOther)
}

// updateOwnerEnrollmentPort is called with the device lock held.
func (d *devicePortal) updateOwnerEnrollmentPort(w http.ResponseWriter, r *http.Request) {
	if d.starting || d.stopping {
		http.Error(w, "Wait for the cluster to finish its current operation.", http.StatusConflict)
		return
	}
	settings := *d.owner
	view := d.ownerSettingsView(settings)
	discoveryPort := settings.DiscoveryPort
	if discoveryPort == 0 {
		discoveryPort = d.discoveryPort
	}
	port, err := parseEnrollmentPort(r.PostForm.Get("enrollment_port"), discoveryPort)
	if err == nil && port != view.EnrollmentPort {
		if ip := net.ParseIP(settings.IP); ip != nil && ipCanBind(ip) {
			probe, bindErr := net.Listen("tcp", net.JoinHostPort(settings.IP, strconv.Itoa(port)))
			if bindErr != nil {
				err = fmt.Errorf("Mesh could not listen on port %d. Choose an available port.", port)
			} else {
				_ = probe.Close()
			}
		}
	}
	if err != nil {
		view.Error = err.Error()
		renderCreatePage(w, r, http.StatusUnprocessableEntity, view)
		return
	}
	if port != view.EnrollmentPort {
		settings.EnrollmentPort = port
		if err := writeOwnerSettings(d.author(), settings); err != nil {
			http.Error(w, "Could not save the enrollment port.", http.StatusInternalServerError)
			return
		}
		d.owner = &settings
		if d.members != nil {
			d.starting = true
			d.stopOwner()
		}
	}
	http.Redirect(w, r, "/create?enrollment_port=saved#enrollment-port", http.StatusSeeOther)
}

func parseEnrollmentPort(value string, discoveryPort int) (int, error) {
	port, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || port < 1 || port > 65535 {
		return 0, errors.New("Enter an enrollment port from 1 to 65535.")
	}
	if port == discoveryPort {
		return 0, errors.New("The enrollment and peer discovery ports must be different.")
	}
	return port, nil
}

func (d *devicePortal) updateOwnerResources(w http.ResponseWriter, r *http.Request) {
	if d.starting || d.stopping {
		http.Error(w, "Wait for the cluster to finish its current operation", http.StatusConflict)
		return
	}
	settings := *d.owner
	view := d.ownerSettingsView(settings)
	resources, err := view.ReadResources(r.PostForm)
	if err != nil {
		view.Error = err.Error()
		renderCreatePage(w, r, http.StatusUnprocessableEntity, view)
		return
	}
	settings.Runtime = resources.Runtime
	settings.DiskMiB, settings.WeightsMiB, settings.CPUThreads = resources.DiskMiB, resources.WeightsMiB, resources.CPUThreads
	if settings != *d.owner {
		cpuOnly := settings.Runtime == d.owner.Runtime && settings.DiskMiB == d.owner.DiskMiB && settings.WeightsMiB == d.owner.WeightsMiB
		if err := writeOwnerSettings(d.author(), settings); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		d.owner = &settings
		if d.members != nil {
			control := d.pages.servingControl()
			if !cpuOnly || (settings.WeightsMiB > 0 && (control == nil || !control.applyCPU(workerThreads(settings.CPUThreads)))) {
				d.starting = true
				d.stopOwner()
			}
		}
	}
	http.Redirect(w, r, "/create?resources=saved#resources", http.StatusSeeOther)
}

// The running issuer reads the saved policy when it issues a grant.
func (d *devicePortal) updateOwnerGrantPolicy(w http.ResponseWriter, r *http.Request) {
	settings := *d.owner
	if !settings.WireGuard || !settings.Directory.Configured() || d.starting || d.stopping {
		http.Error(w, "WireGuard grant policy is unavailable", http.StatusConflict)
		return
	}
	days, err := strconv.Atoi(r.PostForm.Get("grant_days"))
	if err != nil || days < 1 || days > enrollment.MaxWireGuardGrantDays {
		view := d.ownerSettingsView(settings)
		view.Error = fmt.Sprintf("Enter a grant lifetime from 1 to %d days.", enrollment.MaxWireGuardGrantDays)
		renderCreatePage(w, r, http.StatusUnprocessableEntity, view)
		return
	}
	settings.WireGuardGrantDays = days
	if err := writeOwnerSettings(d.author(), settings); err != nil {
		http.Error(w, "Could not save WireGuard grant policy", http.StatusInternalServerError)
		return
	}
	d.owner = &settings
	http.Redirect(w, r, "/create?grant_policy=saved#grant-policy", http.StatusSeeOther)
}

func parseOwnerSettings(view catalogui.CreateView, resources enrollment.WorkerResources) (ownerSettings, error) {
	if view.Name == "" || len(view.Name) > 80 || (view.Mode != "public" && view.Mode != "private") {
		return ownerSettings{}, errors.New("Enter a cluster name and choose who can join.")
	}
	ip, err := selectedNetworkIP(view)
	if err != nil {
		return ownerSettings{}, err
	}
	settings := ownerSettings{Name: view.Name, Mode: view.Mode, IP: ip, DiskMiB: resources.DiskMiB, WeightsMiB: resources.WeightsMiB, CPUThreads: resources.CPUThreads, Runtime: resources.Runtime, WireGuard: view.WireGuard}
	if err := settings.setDirectory(view.Directory); err != nil {
		return ownerSettings{}, err
	}
	return settings, nil
}

// A LAN profile can remember gateway URLs without advertising a directory
// or requiring a signing key before managed setup.
func (s *ownerSettings) setDirectory(d cluster.WireGuardDirectory) error {
	if !s.WireGuard && strings.TrimSpace(d.AuthorityKey) == "" && d.Configured() {
		pending, err := d.NormalizeOrigins()
		if err != nil {
			return err
		}
		s.PendingDirectory = pending
		s.Directory = cluster.WireGuardDirectory{}
		return nil
	}
	directory, err := d.Normalize()
	if err != nil {
		return err
	}
	s.Directory = directory
	s.PendingDirectory = cluster.WireGuardDirectory{}
	return nil
}

func (d *devicePortal) updateOwnerDirectory(w http.ResponseWriter, r *http.Request) {
	if d.starting || d.stopping {
		http.Error(w, "WireGuard directory settings are unavailable during this cluster operation", http.StatusConflict)
		return
	}
	settings := *d.owner
	view := d.ownerSettingsView(settings)
	view.Directory = catalogui.DirectoryForm(r.PostForm)
	if err := settings.setDirectory(view.Directory); err != nil {
		view.Error = err.Error()
		renderCreatePage(w, r, http.StatusUnprocessableEntity, view)
		return
	}
	if settings != *d.owner {
		if err := writeOwnerSettings(d.author(), settings); err != nil {
			http.Error(w, "Could not save the WireGuard directory settings", http.StatusInternalServerError)
			return
		}
		d.owner = &settings
	}
	http.Redirect(w, r, "/create?directory=saved#directory", http.StatusSeeOther)
}

func (d *devicePortal) downloadOwnerDirectory(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.owner == nil || !d.owner.Directory.Configured() {
		http.NotFound(w, r)
		return
	}
	catalogui.DownloadWireGuardDirectory(w, r, d.owner.Directory)
}

func selectedNetworkIP(view catalogui.CreateView) (string, error) {
	if view.WireGuard {
		if !cluster.ValidWireGuardIP(view.WireGuardIP) || !ipCanBind(net.ParseIP(view.WireGuardIP)) {
			return "", errWireGuardIP
		}
		return view.WireGuardIP, nil
	}
	return selectedPeerIP(view.IP, view.DetectedIP)
}

func selectedPeerIP(override, detected string) (string, error) {
	address := override
	if address == "" {
		address = detected
	}
	ip := net.ParseIP(address)
	if !ipCanBind(ip) {
		return "", errPeerIP
	}
	return ip.String(), nil
}

func (d *devicePortal) saveOwner(settings ownerSettings) error {
	staging, err := os.MkdirTemp(d.dir, ".create-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	author := filepath.Join(staging, "owner")
	if _, err := cluster.Create(author, settings.Name, nil); err != nil {
		return err
	}
	if err := writeOwnerSettings(author, settings); err != nil {
		return err
	}
	return os.Rename(author, d.author())
}

func writeOwnerSettings(author string, settings ownerSettings) error {
	raw, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	return cluster.WritePrivate(filepath.Join(author, ownerSettingsFile), raw)
}

func readOwnerSettings(author string) (*ownerSettings, error) {
	raw, err := os.ReadFile(filepath.Join(author, ownerSettingsFile))
	if err != nil {
		return nil, err
	}
	var settings *ownerSettings
	if err := json.Unmarshal(raw, &settings); err != nil || settings == nil {
		return nil, errors.New("invalid saved cluster settings")
	}
	return settings, nil
}

func (d *devicePortal) ownerDirectory() (cluster.WireGuardDirectory, error) {
	settings, err := readOwnerSettings(d.author())
	if err != nil || !settings.WireGuard {
		return cluster.WireGuardDirectory{}, err
	}
	return settings.Directory, nil
}

func (d *devicePortal) ownerGrantDays() int {
	settings, err := readOwnerSettings(d.author())
	if err != nil {
		return 0
	}
	return settings.WireGuardGrantDays
}

func ipCanBind(ip net.IP) bool {
	if ip == nil || ip.IsUnspecified() || ip.IsMulticast() {
		return false
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(ip.String(), "0"))
	if err != nil {
		return false
	}
	listener.Close()
	return true
}

func (d *devicePortal) startOwner() {
	settings := *d.owner
	if settings.WireGuard && cluster.ValidWireGuardIP(settings.IP) && !ipCanBind(net.ParseIP(settings.IP)) {
		d.waitingForTunnel, d.startError = true, ""
		return
	}
	d.waitingForTunnel = false
	if !settings.WireGuard && !ipCanBind(net.ParseIP(settings.IP)) {
		// A saved LAN address can disappear while the portal is offline.
		// Reopen on the current LAN, retaining the cluster and peer keys.
		if detected := defaultPeerIP(); detected != "127.0.0.1" && ipCanBind(net.ParseIP(detected)) {
			settings.IP = detected
			if err := writeOwnerSettings(d.author(), settings); err != nil {
				d.startError = fmt.Sprintf("save current LAN address: %v", err)
				return
			}
			d.owner = &settings
		}
	}
	d.starting, d.startError = true, ""
	done := make(chan struct{})
	d.done = done
	ownerCtx, stop := context.WithCancel(d.ctx)
	d.stopOwner = stop
	go func() {
		defer close(done)
		err := d.serveOwner(ownerCtx, settings)
		stopping := ownerCtx.Err() != nil
		stop()
		d.mu.Lock()
		defer d.mu.Unlock()
		d.starting, d.stopping, d.members = false, false, nil
		settings.PendingDirectory = d.owner.PendingDirectory
		settings.Directory = d.owner.Directory // Directory metadata does not affect the worker lifecycle.
		if d.ctx.Err() == nil && !d.owner.Stopped && *d.owner != settings {
			d.startOwner()
			return
		}
		if !stopping {
			if errors.Is(err, enrollment.ErrTunnelNotReady) {
				d.waitingForTunnel = true
				return
			}
			d.startError = "The cluster worker stopped."
			if err != nil {
				d.startError = err.Error()
			}
		}
	}()
}

func (d *devicePortal) retryOwnerTunnel() {
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-d.ctx.Done():
			return
		case <-tick.C:
			d.mu.Lock()
			if d.ctx.Err() == nil && d.owner != nil && !d.owner.Stopped && d.waitingForTunnel && !d.starting && !d.stopping {
				d.startOwner()
			}
			d.mu.Unlock()
		}
	}
}

func (d *devicePortal) serveOwner(ctx context.Context, settings ownerSettings) error {
	author, ip := d.author(), net.ParseIP(settings.IP)
	if ip == nil {
		return errors.New("invalid saved peer IP")
	}
	if settings.WireGuard {
		if !cluster.ValidWireGuardIP(settings.IP) {
			return errWireGuardIP
		}
		if !ipCanBind(ip) {
			return enrollment.ErrTunnelNotReady
		}
	}
	discoveryPort, enrollPort := settings.DiscoveryPort, settings.EnrollmentPort
	if discoveryPort == 0 {
		discoveryPort = d.discoveryPort
	}
	if enrollPort == 0 {
		enrollPort = d.enrollPort
	}
	peerPort := settings.QUICPort
	if peerPort == 0 {
		peerPort = d.peerPort
	}

	ca, caKey, err := loadEnrollmentCA(filepath.Join(author, "enrollment"), "", "")
	if err != nil {
		return err
	}
	authority, err := enrollment.NewAuthority(ca, caKey)
	if err != nil {
		return err
	}
	desc, err := cluster.ReadDescriptor(author)
	if err != nil {
		return err
	}
	catalog, err := cluster.ReadCatalog(author, desc)
	if err != nil {
		return err
	}
	if catalog.Body.RoutePlacement == nil {
		if err := cluster.WriteRoutePlacement(author, catalog.Body.Revision, cluster.RoutePlacement{}); err != nil {
			return fmt.Errorf("enable route-first placement: %w", err)
		}
	}
	existing, err := os.ReadFile(filepath.Join(author, enrollment.PeerKey))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	cert, key, err := authority.OwnerCredentials(cluster.LoginName(), settings.IP, desc.Body.ID, existing)
	if err != nil {
		return err
	}
	for file, raw := range map[string][]byte{enrollment.PeerCA: ca, enrollment.PeerCert: cert, enrollment.PeerKey: key} {
		if err := cluster.WritePrivate(filepath.Join(author, file), raw); err != nil {
			return err
		}
	}
	bindIP := ip
	if !settings.WireGuard && !ip.IsLoopback() {
		bindIP = net.IPv4zero
		if ip.To4() == nil {
			bindIP = net.IPv6zero
		}
	}
	config := managedWorkerConfig(author, bindIP, discoveryPort, nil, false)
	config.metrics, config.metricsHost = d.metrics, d.metricsHost
	if config.metrics != "" {
		config.metricsRoutes = http.NewServeMux()
	}
	config.discovery.ServeRelay = d.serveRelay && !settings.WireGuard
	config.discovery.DiscoverLAN = !settings.WireGuard
	config.discovery.RecoverOnNetworkChange = settings.WireGuard
	config.memberLeaf = ownerMembership(authority, cluster.LoginName(), settings.IP, desc.Body.ID, key, cert)
	rt, err := d.stageRuntime.preferred(settings.Runtime)
	if err != nil {
		return err
	}
	execution := managedRuntimeConfig(author, settings.DiskMiB, settings.WeightsMiB, settings.CPUThreads, rt)
	family := "ip6"
	if bindIP.To4() != nil {
		family = "ip4"
	}
	config.discovery.ListenQUIC = fmt.Sprintf("/%s/%s/udp/%d/quic-v1", family, bindIP, peerPort)
	config.source = filepath.Join(author, cluster.CatalogFile)
	return config.runAutomatic(ctx, execution, func(service context.Context, worker workerNode, workerCache func() map[string]string) (func(), error) {
		store, node := worker.store, worker.node
		var enrolled func() []enrollment.Entry
		var publicJoinIssuer, approvalIssuer *enrollment.Issuer
		editor, err := catalogui.NewManaged(service, author, store, node.CapacityOffers)
		if err != nil {
			return nil, err
		}
		endpoint := net.JoinHostPort(settings.IP, strconv.Itoa(enrollPort))
		family := "ip6"
		if ip.To4() != nil {
			family = "ip4"
		}
		seed := fmt.Sprintf("/%s/%s/tcp/%d/p2p/%s", family, settings.IP, discoveryPort, node.ID())
		managedDir := ""
		if settings.ManagedTunnel {
			managedDir = d.managedDir()
		}
		members, closeIssuer, err := openIssuer(ctx, enrollmentConfig{managedDir: managedDir,
			author: author, listen: endpoint, endpoint: "https://" + endpoint, mode: settings.Mode,
			seeds: []string{seed}, wireGuard: settings.WireGuard, directory: d.ownerDirectory, grantDays: d.ownerGrantDays,
			publicDirectory: func() (string, error) { return d.invitePublicDirectory(author) },
			devices: catalogui.MemberDevices{Lookup: node.WorkerSnapshots, Logs: true, ServingToken: d.token, Owner: catalogui.MemberOwner{
				PeerID: node.ID(), Name: worker.identity.Name, Platform: runtime.GOOS + "/" + runtime.GOARCH, Address: settings.IP,
			}},
			onIssuer: func(issuer *enrollment.Issuer) {
				enrolled = issuer.Entries
				approvalIssuer = issuer
				if settings.Mode == "public" && settings.ManagedTunnel {
					publicJoinIssuer = issuer
					go issuer.RunPublicJoinGrants(service)
				}
				if config.metricsRoutes != nil {
					mountPeerMetrics(config.metricsRoutes, node.ID(), issuer.Entries, func(ctx context.Context, peerID string) ([]byte, error) {
						return node.ReadNodeMetrics(ctx, author, store.Descriptor, peerID)
					})
				}
			},
		}, "/cluster")
		if err != nil {
			return nil, err
		}
		placementPage := newFleetMonitor(author, worker)
		detach, err := d.pages.attachEditor(service, worker, d.admin.protect(placementPage.editor(editor)), workerCache)
		if err != nil {
			closeIssuer()
			return nil, err
		}
		go placementPage.run(service)
		d.mu.Lock()
		d.members, d.starting, d.publicJoinIssuer = members, false, publicJoinIssuer
		d.approvalIssuer = approvalIssuer
		d.wakePublicListing()
		d.readPeerLogs = func(ctx context.Context, peerID string) ([]telemetry.NodeLogEntry, error) {
			return node.ReadNodeLogs(ctx, author, store.Descriptor, peerID)
		}
		d.stageHistory = &stageHistorySource{
			read: d.readPeerLogs,
			lookup: func(stage discovery.Stage) ([]stageHistoryWorker, bool) {
				catalog, _ := store.Current()
				valid := slices.ContainsFunc(cluster.StagedModels(catalog), func(model cluster.Model) bool {
					return stage.Model == model.Alias && stage.Bundle == model.Bundle && stage.Rank < model.Stages
				})
				if !valid {
					return nil, false
				}
				workers := []stageHistoryWorker{{ID: node.ID(), Name: worker.identity.Name, Local: true}}
				seen := map[string]bool{node.ID(): true}
				for _, entry := range enrolled() {
					id := entry.PeerID()
					if entry.Status.State != enrollment.Approved || id == "" || seen[id] {
						continue
					}
					seen[id] = true
					workers = append(workers, stageHistoryWorker{ID: id, Name: entry.Request.Name})
				}
				return workers, true
			},
		}
		d.controlPeerServing = func(ctx context.Context, id string, paused bool) error {
			if id == node.ID() && worker.control != nil {
				return worker.control.pause(paused)
			}
			for _, entry := range enrolled() {
				if entry.Status.State == enrollment.Approved && entry.PeerID() == id {
					return node.SetWorkerPaused(ctx, author, store.Descriptor, id, paused)
				}
			}
			return errors.New("worker is not enrolled in this cluster")
		}
		d.mu.Unlock()
		return func() {
			d.approvalOps.Lock()
			defer d.approvalOps.Unlock()
			d.mu.Lock()
			d.readPeerLogs = nil
			d.stageHistory = nil
			d.controlPeerServing = nil
			d.publicJoinIssuer = nil
			d.approvalIssuer = nil
			d.mu.Unlock()
			closeIssuer()
			detach()
		}, nil
	})
}

func ownerMembership(authority enrollment.Authority, name, ip, id string, key, initial []byte) func() ([]byte, error) {
	var mu sync.Mutex
	var leaf *x509.Certificate
	raw := initial
	return func() ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		if leaf == nil || time.Until(leaf.NotAfter) <= time.Hour {
			if leaf != nil {
				next, _, err := authority.OwnerCredentials(name, ip, id, key)
				if err != nil {
					return nil, err
				}
				raw = next
			}
			block, _ := pem.Decode(raw)
			if block == nil {
				return nil, errors.New("invalid owner certificate")
			}
			next, err := x509.ParseCertificate(block.Bytes)
			if err != nil {
				return nil, err
			}
			leaf = next
		}
		return leaf.Raw, nil
	}
}

func defaultPeerIP() string {
	ifaces, _ := net.Interfaces()
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addresses, _ := iface.Addrs()
		for _, addr := range addresses {
			ip, _, err := net.ParseCIDR(addr.String())
			if err == nil && ip.To4() != nil && ip.IsPrivate() {
				return ip.String()
			}
		}
	}
	return "127.0.0.1"
}

// The publisher's grant is separate from the privileged tunnel service copy.
// Only display metadata for the selected directory authority.
func showHomeGrant(view *catalogui.CreateView, dir string) {
	if !view.Directory.Configured() {
		return
	}
	pub, err := os.ReadFile(filepath.Join(dir, "authority.pub"))
	if err != nil || strings.TrimSpace(string(pub)) != view.Directory.AuthorityKey {
		return
	}
	var grant struct {
		Body struct {
			Address string
			Expires int64
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, "home.grant.json"))
	if err != nil || json.Unmarshal(raw, &grant) != nil || !cluster.ValidWireGuardIP(grant.Body.Address) || grant.Body.Expires <= 0 {
		return
	}
	if view.WireGuardIP == "" {
		view.WireGuardIP = grant.Body.Address
	}
	if view.WireGuardIP != grant.Body.Address {
		return
	}
	end := time.Unix(grant.Body.Expires, 0)
	view.GrantExpiry = end.Format("2 Jan 2006, 15:04 MST")
	view.GrantExpired = !time.Now().Before(end)
}
