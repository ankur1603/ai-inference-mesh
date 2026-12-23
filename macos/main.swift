import AppKit
#if !MESH_FORMULA
import Sparkle
#endif
import ServiceManagement

final class MeshApp: NSObject, NSApplicationDelegate, NSMenuDelegate {
    private let files = FileManager.default
    private let login = SMAppService.mainApp
    private var portal: URL? {
        didSet { dashboard.isEnabled = portal != nil }
    }
    private let dashboard = NSMenuItem()
    private let home = FileManager.default.homeDirectoryForCurrentUser
    private lazy var agent = home.appendingPathComponent("Library/LaunchAgents/org.ai-inference-mesh.startup.lan-portal.plist")
    private lazy var logs = home.appendingPathComponent("Library/Logs/Mesh")
    private lazy var log = logs.appendingPathComponent("portal.log")
    private lazy var updateLog = logs.appendingPathComponent("homebrew.log")
    private lazy var item = NSStatusBar.system.statusItem(withLength: NSStatusItem.variableLength)
    private let status = NSMenuItem()
    #if MESH_FORMULA
    private let brewManaged = true
    #else
    private var updates: SPUStandardUpdaterController?
    private lazy var brewManaged = Bundle.main.object(forInfoDictionaryKey: "MeshBrewPreview") as? Bool == true
        && Bundle.main.bundlePath == "/Applications/Mesh.app"
        && files.fileExists(atPath: "/opt/homebrew/Caskroom/ai-inference-mesh")
    #endif
    private var brewCheck: Process?
    private var updateProgress: Timer?
    private var upgradeReady = false
    private var dailyUpdates: Bool { !UserDefaults.standard.bool(forKey: "DisableDailyBrewUpdates") }
    private let check = NSMenuItem()
    private let automatic = NSMenuItem()
    private let showUpdateLog = NSMenuItem()
    private let launch = NSMenuItem()
    private let restart = NSMenuItem()
    private var child: Process?
    private var restarting = false
    private var quitting = false
    private var oldAgent: Bool { files.fileExists(atPath: agent.path) }

    #if MESH_FORMULA
    private let release = NSMenuItem()
    private let runningVersion = Bundle.main.object(forInfoDictionaryKey: "MeshReleaseVersion") as? String ?? "local build"

    private func refreshVersion() {
        release.title = "Mesh " + runningVersion
        let stable = URL(fileURLWithPath: "/opt/homebrew/opt/mesh-local/libexec/Mesh.app/Contents/Info.plist")
        guard brewCheck == nil, Bundle.main.bundleURL.resolvingSymlinksInPath().path.hasPrefix("/opt/homebrew/Cellar/mesh-local/"),
              let data = try? Data(contentsOf: stable),
              let info = try? PropertyListDecoder().decode(ReleaseInfo.self, from: data),
              info.MeshReleaseVersion != runningVersion else { return }
        upgradeReady = true
        check.title = info.MeshReleaseVersion + " installed · Quit and Reopen Mesh"
    }

    private struct ReleaseInfo: Decodable { let MeshReleaseVersion: String }

    private var pendingRecovery: Recovery?
    private var confirmedTunnels = [String]()
    private var confirming = false
    private var revealDashboard = false
    private static let request = Notification.Name("org.ai-inference-mesh.desktop.recovery")

    private func configureRecovery(_ menu: NSMenu) {
        let sub = NSMenu(title: "Reset & Recovery")
        for action in Recovery.allCases {
            let entry = sub.addItem(withTitle: action.title + "…", action: #selector(selectRecovery(_:)), keyEquivalent: "")
            entry.target = self
            entry.representedObject = action.rawValue
        }
        let parent = menu.addItem(withTitle: sub.title, action: nil, keyEquivalent: "")
        parent.submenu = sub
        parent.isEnabled = true
        DistributedNotificationCenter.default().addObserver(self, selector: #selector(requestRecovery(_:)),
            name: Self.request, object: nil)
    }

    @objc private func selectRecovery(_ entry: NSMenuItem) {
        if let value = entry.representedObject as? String { confirmRecovery(value) }
    }

    @objc private func requestRecovery(_ note: Notification) {
        if let value = note.object as? String { confirmRecovery(value) }
    }

    private func confirmRecovery(_ value: String) {
        guard let action = Recovery(rawValue: value), !confirming, pendingRecovery == nil else { return }
        confirming = true
        defer { confirming = false }
        NSApp.activate(ignoringOtherApps: true)
        guard !oldAgent, !restarting, !quitting, brewCheck == nil, !upgradeReady,
              ProcessInfo.processInfo.environment["MESH_DATA_DIR"] == nil,
              ProcessInfo.processInfo.environment["HOME"] == home.path else {
            NSAlert(error: Recovery.failure("Use the default data directory, stop any legacy agent and finish pending updates or restarts first.")).runModal()
            return
        }
        let alert = NSAlert()
        alert.alertStyle = .critical
        alert.messageText = action.title + "?"
        alert.informativeText = action.detail + "\n\nMesh will stop and reopen the portal. This cannot be undone."
        alert.addButton(withTitle: "Cancel").keyEquivalent = "\r"
        alert.addButton(withTitle: action.title).hasDestructiveAction = true
        let field = NSTextField(frame: NSRect(x: 0, y: 0, width: 270, height: 24))
        var tunnels = [String]()
        if action == .factory {
            do { tunnels = try MeshTunnels.installed() }
            catch { NSAlert(error: error).runModal(); return }
            if !tunnels.isEmpty {
                alert.informativeText += "\n\nRemove these Mesh WireGuard tunnels for all users of this Mac, including their keys and settings?\n" + tunnels.joined(separator: ", ") + "\nAdministrator approval is required."
            }
            alert.informativeText += "\n\nType RESET to confirm permanent deletion."
            alert.accessoryView = field
        }
        guard alert.runModal() == .alertSecondButtonReturn, !quitting,
              action != .factory || field.stringValue == "RESET" else { return }
        confirmedTunnels = tunnels
        pendingRecovery = action
        if child == nil { finishRecovery() } else { restartPortal() }
    }

    private func finishRecovery() {
        guard let action = pendingRecovery else { return }
        do {
            try action.perform(device: home.appendingPathComponent("Library/Application Support/AI Inference Mesh/device")) {
                try MeshTunnels.remove(confirmedTunnels)
            }
            if action == .factory {
                UserDefaults.standard.removePersistentDomain(forName: Bundle.main.bundleIdentifier!)
            }
            revealDashboard = true
        } catch { NSAlert(error: error).runModal() }
        confirmedTunnels = []
        pendingRecovery = nil
        restarting = false
        start()
    }
    #endif

    func applicationDidFinishLaunching(_ notification: Notification) {
        item.button?.image = NSImage(systemSymbolName: "point.3.connected.trianglepath.dotted", accessibilityDescription: "Mesh")
            ?? NSImage(systemSymbolName: "network", accessibilityDescription: "Mesh")
        let menu = NSMenu()
        menu.delegate = self
        menu.autoenablesItems = false
        func add(_ title: String, _ action: Selector, _ entry: NSMenuItem = NSMenuItem()) {
            entry.title = title
            entry.target = self
            entry.action = action
            menu.addItem(entry)
        }
        #if MESH_FORMULA
        refreshVersion()
        release.isEnabled = false
        menu.addItem(release)
        #endif
        status.isEnabled = false
        menu.addItem(status)
        dashboard.isEnabled = false
        add("Open Dashboard", #selector(openPortal), dashboard)
        add("Show Logs", #selector(showLogs))
        add("Restart Portal", #selector(restartPortal), restart)
        menu.addItem(.separator())
        #if MESH_FORMULA
        configureRecovery(menu)
        add("Check for Homebrew Updates…", #selector(checkNow), check)
        add("Update Daily with Homebrew", #selector(toggleChecks), automatic)
        #else
        if Bundle.main.object(forInfoDictionaryKey: "SUPublicEDKey") != nil {
            updates = SPUStandardUpdaterController(startingUpdater: true, updaterDelegate: nil,
                                                   userDriverDelegate: nil)
            add("Check for Updates…", #selector(checkNow), check)
            add("Automatically Check for Updates", #selector(toggleChecks), automatic)
        } else {
            if brewManaged {
                add("Check for Homebrew Updates…", #selector(checkNow), check)
                add("Update Daily with Homebrew", #selector(toggleChecks), automatic)
            } else {
                check.title = "Local build · Updates unavailable"
                check.isEnabled = false
                menu.addItem(check)
            }
        }
        #endif
        if brewManaged {
            add("Show Update Log", #selector(openUpdateLog), showUpdateLog)
        }
        menu.addItem(.separator())
        add("Launch at Login", #selector(toggleLogin), launch)
        add("Login Items Settings…", #selector(settings))
        menu.addItem(.separator())
        add("Quit Mesh", #selector(quit))
        item.menu = menu
        if CommandLine.arguments.contains("--enable-login") && login.status != .enabled {
            toggleLogin()
        }
        start()
        #if MESH_FORMULA
        if CommandLine.arguments.count == 3, CommandLine.arguments[1] == "reset" {
            DispatchQueue.main.async { self.confirmRecovery(CommandLine.arguments[2]) }
        }
        #endif
        if brewManaged {
            Timer.scheduledTimer(withTimeInterval: 3600, repeats: true) { [weak self] _ in self?.checkIfDue() }
            DispatchQueue.main.asyncAfter(deadline: .now() + 30) { [weak self] in self?.checkIfDue() }
        }
        Timer.scheduledTimer(withTimeInterval: 5, repeats: true) { [weak self] _ in self?.probe() }
    }

    func menuWillOpen(_ menu: NSMenu) {
        #if MESH_FORMULA
        refreshVersion()
        #endif
        #if !MESH_FORMULA
        check.isEnabled = updates?.updater.canCheckForUpdates == true && !restarting
        automatic.state = updates?.updater.automaticallyChecksForUpdates == true ? .on : .off
        #endif
        if brewManaged {
            refreshUpdateProgress()
            check.isEnabled = brewCheck == nil && !upgradeReady
            automatic.state = dailyUpdates ? .on : .off
            showUpdateLog.isEnabled = files.fileExists(atPath: updateLog.path)
        }
        launch.state = login.status == .enabled ? .on : .off
        launch.title = login.status == .requiresApproval ? "Approve in Login Items…" : "Launch at Login"
        launch.isEnabled = !oldAgent
        restart.title = child == nil ? "Start Portal" : "Restart Portal"
        restart.isEnabled = !oldAgent && !restarting
        #if MESH_FORMULA
        restart.isEnabled = restart.isEnabled && !confirming && pendingRecovery == nil
        #endif
        probe()
    }

    private func report(_ message: String) {
        status.title = message
        item.button?.toolTip = message
    }

    private func probe() {
        guard let portal, let process = child, process.isRunning, !restarting else { return }
        var request = URLRequest(url: portal, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 2)
        request.httpMethod = "HEAD"
        URLSession.shared.dataTask(with: request) { _, response, _ in
            DispatchQueue.main.async {
                guard self.child === process, process.isRunning, !self.restarting else { return }
                self.report(response is HTTPURLResponse ? "Portal online · \(portal.port!)" : "Waiting for portal…")
            }
        }.resume()
    }

    private func start() {
        guard child == nil, !quitting else { return }
        guard !oldAgent else {
            report("Portal managed by existing login agent")
            return
        }
        do {
            try files.createDirectory(at: logs, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
            if !files.fileExists(atPath: log.path) {
                files.createFile(atPath: log.path, contents: nil, attributes: [.posixPermissions: 0o600])
            }
            let output = try FileHandle(forWritingTo: log)
            defer { try? output.close() }
            try output.seekToEnd()
            let runtime = Bundle.main.resourceURL!.appendingPathComponent("runtime")
            let process = Process()
            process.executableURL = runtime.appendingPathComponent("mesh")
            process.arguments = ["portal", "-print-port"]
            process.currentDirectoryURL = runtime
            var environment = ProcessInfo.processInfo.environment
            environment["PYTHONDONTWRITEBYTECODE"] = "1"
            environment["PYTHONNOUSERSITE"] = "1"
            environment.removeValue(forKey: "MESH_RUNTIME_CONFIG")
            process.environment = environment
            let ports = Pipe()
            process.standardOutput = ports
            process.standardError = output
            process.terminationHandler = { process in
                DispatchQueue.main.async { self.exited(process) }
            }
            try process.run()
            child = process
            report("Starting portal…")
            // Only trust the port reported by this child after it has bound the socket.
            DispatchQueue.global().async {
                let reader = ports.fileHandleForReading
                var line = Data()
                while line.count <= 5 {
                    guard let byte = reader.readData(ofLength: 1).first else { return }
                    if byte == 10 { break }
                    line.append(byte)
                }
                guard let port = UInt16(String(decoding: line, as: UTF8.self)), port > 0 else { return }
                DispatchQueue.main.async {
                    guard self.child === process, process.isRunning, !self.restarting else { return }
                    self.portal = URL(string: "http://127.0.0.1:\(port)/")
                    self.report("Portal · \(port)")
                    #if MESH_FORMULA
                    if self.revealDashboard {
                        self.revealDashboard = false
                        self.openPortal()
                    }
                    #endif
                    self.probe()
                }
            }
        } catch {
            report(error.localizedDescription)
        }
    }

    private func exited(_ process: Process) {
        guard child === process else { return }
        portal = nil
        child = nil
        if quitting {
            NSApp.reply(toApplicationShouldTerminate: true)
        } else if restarting {
            #if MESH_FORMULA
            if pendingRecovery != nil { finishRecovery(); return }
            #endif
            restarting = false
            start()
        } else {
            report("Portal stopped (\(process.terminationStatus)) · See logs")
        }
    }

    @objc private func restartPortal() {
        guard let process = child else { start(); return }
        portal = nil
        restarting = true
        report("Restarting portal…")
        stopPortal(process)
    }

    private func stopPortal(_ process: Process) {
        guard process.isRunning else { return }
        process.terminate()
        // A blocked worker can keep the portal alive and hold the state lock.
        DispatchQueue.main.asyncAfter(deadline: .now() + .seconds(15)) { [weak self, weak process] in
            guard let self, let process, self.child === process, process.isRunning else { return }
            NSLog("Mesh portal did not shut down within 15 seconds. Stopping PID %d.", process.processIdentifier)
            kill(process.processIdentifier, SIGKILL)
        }
    }

    private func checkIfDue() {
        let last = UserDefaults.standard.double(forKey: "LastBrewCheck")
        if dailyUpdates && Date().timeIntervalSince1970 - last >= 86400 { checkNow() }
    }

    private func refreshUpdateProgress() {
        guard brewCheck != nil, check.title != "Installing Homebrew Update…",
              let log = try? FileHandle(forReadingFrom: updateLog) else { return }
        defer { try? log.close() }
        if let data = try? log.read(upToCount: 32768),
           String(decoding: data, as: UTF8.self).contains("Mesh: Installing Homebrew update") {
            check.title = "Installing Homebrew Update…"
        }
    }

    @objc private func openUpdateLog() {
        NSWorkspace.shared.open(updateLog)
    }

    @objc private func checkNow() {
        #if !MESH_FORMULA
        guard brewManaged else { updates?.checkForUpdates(nil); return }
        #endif
        #if MESH_FORMULA
        guard !confirming, pendingRecovery == nil else { return }
        #endif
        guard brewCheck == nil, !upgradeReady, !quitting, let resources = Bundle.main.resourceURL else { return }
        let task = Process()
        task.executableURL = URL(fileURLWithPath: "/bin/bash")
        task.arguments = [resources.appendingPathComponent("brew-update.sh").path, Bundle.main.bundlePath]
        task.standardInput = FileHandle.nullDevice
        do {
            try files.createDirectory(at: logs, withIntermediateDirectories: true)
            files.createFile(atPath: updateLog.path, contents: nil, attributes: [.posixPermissions: 0o600])
            let output = try FileHandle(forWritingTo: updateLog)
            defer { try? output.close() }
            try output.truncate(atOffset: 0)
            task.standardOutput = output
            task.standardError = output
            task.terminationHandler = { [weak self] finished in
                DispatchQueue.main.async {
                    guard let self else { return }
                    self.updateProgress?.invalidate()
                    self.updateProgress = nil
                    self.brewCheck = nil
                    switch finished.terminationStatus {
                    case 0: self.check.title = "Up to Date · Check Again"
                    case 10:
                        self.upgradeReady = true
                        self.check.title = "Updated · Quit and Reopen Mesh"
                    default: self.check.title = "Homebrew Update Failed · Retry"
                    }
                }
            }
            try task.run()
            brewCheck = task
            check.title = "Checking for Updates…"
            let timer = Timer(timeInterval: 1, repeats: true) { [weak self] _ in self?.refreshUpdateProgress() }
            updateProgress = timer
            RunLoop.main.add(timer, forMode: .common)
            UserDefaults.standard.set(Date().timeIntervalSince1970, forKey: "LastBrewCheck")
        } catch {
            check.title = "Homebrew Unavailable · Retry"
        }
    }
    @objc private func toggleChecks() {
        if brewManaged {
            UserDefaults.standard.set(dailyUpdates, forKey: "DisableDailyBrewUpdates")
            automatic.state = dailyUpdates ? .on : .off
            checkIfDue()
            return
        }
        #if !MESH_FORMULA
        guard let updater = updates?.updater else { return }
        updater.automaticallyChecksForUpdates.toggle()
        automatic.state = updater.automaticallyChecksForUpdates ? .on : .off
        #endif
    }

    @objc private func openPortal() {
        if let portal, child?.isRunning == true { NSWorkspace.shared.open(portal) }
    }
    @objc private func showLogs() {
        let path = oldAgent ? home.appendingPathComponent("Library/Application Support/AI Inference Mesh/device/lan-login.log") : log
        NSWorkspace.shared.activateFileViewerSelecting([path])
    }
    @objc private func settings() { SMAppService.openSystemSettingsLoginItems() }
    @objc private func toggleLogin() {
        do {
            switch login.status {
            case .enabled: try login.unregister()
            case .requiresApproval: settings()
            default:
                try login.register()
                if login.status == .requiresApproval { settings() }
            }
        } catch {
            NSAlert(error: error).runModal()
        }
    }
    @objc private func quit() { NSApp.terminate(nil) }
    func applicationShouldTerminate(_ sender: NSApplication) -> NSApplication.TerminateReply {
        guard let process = child, process.isRunning else { return .terminateNow }
        quitting = true
        stopPortal(process)
        return .terminateLater
    }
}

#if MESH_FORMULA
// A second launch can only request a confirmation dialog in the running app.
if CommandLine.arguments.count == 3, CommandLine.arguments[1] == "reset",
   let id = Bundle.main.bundleIdentifier,
   NSRunningApplication.runningApplications(withBundleIdentifier: id).contains(where: {
       $0.processIdentifier != getpid() && $0.bundleURL?.resolvingSymlinksInPath() == Bundle.main.bundleURL.resolvingSymlinksInPath()
   }) {
    DistributedNotificationCenter.default().postNotificationName(Notification.Name("org.ai-inference-mesh.desktop.recovery"),
        object: CommandLine.arguments[2], userInfo: nil, deliverImmediately: true)
    exit(0)
}
#endif
let delegate = MeshApp()
let app = NSApplication.shared
app.delegate = delegate
app.run()
