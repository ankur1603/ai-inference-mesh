import Foundation
import Darwin
import Security

enum Recovery: String, CaseIterable {
    case layers = "--layers", leave = "--leave", factory = "--all"

    var title: String {
        switch self {
        case .layers: return "Clear Downloaded Layers"
        case .leave: return "Leave Mesh and Remove Enrollment"
        case .factory: return "Factory Reset"
        }
    }

    var detail: String {
        switch self {
        case .layers: return "Delete cached layers and model downloads for active profiles. Workers may immediately download them again. Enrollment stays intact."
        case .leave: return "Delete this Mac’s joined profile, credentials and downloads. Rejoining requires a new enrollment. Remote membership records remain."
        case .factory: return "Delete all saved meshes, credentials, local cluster authority, cached downloads and app preferences. Other Macs may lose access permanently. Backups, separate model libraries, login settings and unrelated VPN settings stay intact."
        }
    }

    static func failure(_ message: String) -> NSError {
        NSError(domain: "Mesh Recovery", code: 1, userInfo: [NSLocalizedDescriptionKey: message])
    }

    // The caller stops its portal first. Hold the same advisory locks as the Go services.
    func perform(device: URL, removeTunnels: () throws -> Void = {}) throws {
        var descriptors = [Int32]()
        defer { for fd in descriptors { close(fd) } }
        func lock(_ path: URL) throws {
            let fd = open(path.path, O_RDWR | O_CREAT | O_NOFOLLOW | O_NONBLOCK, 0o600)
            guard fd >= 0 else { throw Self.failure("Cannot open lock at " + path.path) }
            descriptors.append(fd)
            var info = stat()
            guard fstat(fd, &info) == 0, info.st_mode & S_IFMT == S_IFREG,
                  flock(fd, LOCK_EX | LOCK_NB) == 0 else {
                throw Self.failure("Stop all other Mesh portals and workers first. Busy lock at " + path.path)
            }
        }
        func exists(_ path: URL, directory: Bool = true) throws -> Bool {
            var info = stat()
            guard lstat(path.path, &info) == 0 else {
                if errno == ENOENT { return false }
                throw Self.failure("Cannot inspect " + path.path)
            }
            guard info.st_mode & S_IFMT == (directory ? S_IFDIR : S_IFREG) else {
                throw Self.failure("Refusing unexpected file or symbolic link at " + path.path)
            }
            return true
        }
        guard try exists(device.deletingLastPathComponent()), try exists(device) else {
            if self == .factory { try removeTunnels() }
            return
        }
        try lock(device.appendingPathComponent(".device-portal.lock"))
        var targets = [URL]()
        var profiles = [device]
        if self == .factory {
            let hosted = device.appendingPathComponent("hosted")
            if try exists(hosted) {
                profiles.append(hosted)
                targets.append(hosted)
            }
            for collection in ["memberships", "owned"] {
                let folder = device.appendingPathComponent(collection)
                guard try exists(folder) else { continue }
                let entries = try FileManager.default.contentsOfDirectory(at: folder, includingPropertiesForKeys: nil)
                for entry in entries where entry.lastPathComponent != ".DS_Store" {
                    let id = entry.lastPathComponent.utf8
                    guard id.count == 64, id.allSatisfy({ (48...57).contains($0) || (97...102).contains($0) }),
                          try exists(entry) else {
                        throw Self.failure("Unexpected saved mesh at " + entry.path)
                    }
                    profiles.append(entry)
                }
                targets.append(folder)
            }
        }
        var authorityAccounts = Set<String>()
        for profileRoot in profiles {
            if profileRoot != device { try lock(profileRoot.appendingPathComponent(".device-portal.lock")) }
            for name in self == .leave ? ["joined"] : ["joined", "owner"] {
                let profile = profileRoot.appendingPathComponent(name)
                guard try exists(profile) else { continue }
                for file in [".join-portal.lock", ".cluster.lock", ".issuer.lock", "host.lock"] {
                    try lock(profile.appendingPathComponent(file))
                }
                if self == .layers {
                    for cache in ["stage-cache", "model-cache"] {
                        let path = profile.appendingPathComponent(cache)
                        if try exists(path) { targets.append(path) }
                    }
                } else if profileRoot == device {
                    targets.append(profile)
                }
            }
            if self == .factory {
                let managed = profileRoot.appendingPathComponent("managed-wireguard")
                let account = managed.appendingPathComponent("account")
                if try exists(managed) {
                    if profileRoot == device { targets.append(managed) }
                    if try exists(account, directory: false) {
                        let name = try String(contentsOf: account, encoding: .utf8)
                        guard name.utf8.count == 26, name.utf8.allSatisfy({ (65...90).contains($0) || (50...55).contains($0) }) else {
                            throw Self.failure("Invalid managed WireGuard Keychain reference.")
                        }
                        authorityAccounts.insert(name)
                    }
                }
            }
        }
        if self == .leave && targets.isEmpty { throw Self.failure("No joined profile on this Mac.") }
        if self == .factory {
            for name in ["admin.token", "active-mesh"] {
                let file = device.appendingPathComponent(name)
                if try exists(file, directory: false) { targets.append(file) }
            }
            try removeTunnels()
            for name in authorityAccounts {
                let query: [String: Any] = [
                    kSecClass as String: kSecClassGenericPassword,
                    kSecAttrService as String: "org.ai-inference-mesh.wireguard.authority",
                    kSecAttrAccount as String: name
                ]
                let status = SecItemDelete(query as CFDictionary)
                guard status == errSecSuccess || status == errSecItemNotFound else {
                    throw Self.failure("Could not remove the managed WireGuard authority from Keychain.")
                }
            }
        }
        for target in targets { try FileManager.default.removeItem(at: target) }
    }
}

// Only service registrations created by the Mesh companion are eligible.
// Never enumerate generic WireGuard interfaces or remove shared tools.
struct MeshTunnels {
    static let prefix = "org.ai-inference-mesh.wireguard.tunnel."
    static let base = "/Library/Application Support/AI Inference Mesh WireGuard"
    static let registrations = URL(fileURLWithPath: "/Library/LaunchDaemons")
    private struct Definition: Decodable {
        let Label: String
        let ProgramArguments: [String]
    }

    static func validate(_ file: String, data: Data) throws -> String {
        let name = String(file.dropFirst(prefix.count).dropLast(6))
        let label = prefix + name
        guard file == label + ".plist",
              name.range(of: #"\A[a-z0-9][a-z0-9-]{0,10}\z"#, options: .regularExpression) != nil,
              let definition = try? PropertyListDecoder().decode(Definition.self, from: data),
              definition.Label == label,
              definition.ProgramArguments == [base + "/" + name + "/mesh-vpn", "service", "run", "-name", name] else {
            throw Recovery.failure("Unexpected Mesh WireGuard registration at " + file + ". No reset performed.")
        }
        return name
    }

    static func installed() throws -> [String] {
        let files = try FileManager.default.contentsOfDirectory(atPath: registrations.path)
        return try files.filter { $0.hasPrefix(prefix) && $0.hasSuffix(".plist") }.sorted().map { file in
            let url = registrations.appendingPathComponent(file)
            var info = stat()
            guard lstat(url.path, &info) == 0, info.st_mode & S_IFMT == S_IFREG,
                  info.st_uid == 0, info.st_mode & 0o022 == 0 else {
                throw Recovery.failure("Unsafe Mesh WireGuard registration at " + file)
            }
            return try validate(file, data: Data(contentsOf: url))
        }
    }

    static func remove(_ confirmed: [String], list: () throws -> [String] = installed,
                       run: ([String]) throws -> Void = authorize) throws {
        guard try list() == confirmed else {
            throw Recovery.failure("Mesh WireGuard registrations changed. Review the list and retry.")
        }
        guard !confirmed.isEmpty else { return }
        try run(confirmed)
        guard try list().isEmpty else { throw Recovery.failure("Mesh WireGuard removal was incomplete. Check the remaining services and retry.") }
    }

    // Run only the system-installed companion under its root-owned service directory.
    // Stop first so launchd can finish the tunnel shutdown before removing its keys.
    static let script = #"""
    set -eu
    base='/Library/Application Support/AI Inference Mesh WireGuard'
    for name do
        dir="$base/$name"
        for path in "$base" "$dir" "$dir/mesh-vpn"; do
            test ! -L "$path"
            test "$(/usr/bin/stat -f '%u:%Lp' "$path")" = 0:700
        done
        test -f "$dir/mesh-vpn"
        test -x "$dir/mesh-vpn"
    done
    for name do
        dir="$base/$name"
        "$dir/mesh-vpn" service stop -name "$name"
        i=0
        while test -e "$dir/owns-tunnel" && test "$i" -lt 30; do
            /bin/sleep 1
            i=$((i+1))
        done
        test ! -e "$dir/owns-tunnel"
        "$dir/mesh-vpn" service remove -name "$name"
        test ! -e "$dir"
    done
    """#

    private static func authorize(_ names: [String]) throws {
        let apple = """
        on run argv
            set cmd to "/bin/sh -c"
            repeat with arg in argv
                set cmd to cmd & space & quoted form of (arg as text)
            end repeat
            do shell script cmd with administrator privileges
        end run
        """
        let process = Process()
        process.executableURL = URL(fileURLWithPath: "/usr/bin/osascript")
        process.arguments = ["-e", apple, script, "mesh-reset"] + names
        try process.run()
        process.waitUntilExit()
        guard process.terminationStatus == 0 else {
            throw Recovery.failure("WireGuard cleanup was canceled or failed. Some tunnels may have stopped or been removed. Local profiles were kept. Check Mesh services before retrying.")
        }
    }
}
