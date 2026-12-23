import Foundation
import Darwin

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
        case .factory: return "Delete active owner and joined profiles, credentials, local cluster authority, cached downloads and app preferences. Other Macs may lose access permanently. Backups, separate model libraries, login settings and system VPN settings stay intact."
        }
    }

    static func failure(_ message: String) -> NSError {
        NSError(domain: "Mesh Recovery", code: 1, userInfo: [NSLocalizedDescriptionKey: message])
    }

    // The caller stops its portal first. Hold the same advisory locks as the Go services.
    func perform(device: URL) throws {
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
        guard try exists(device.deletingLastPathComponent()), try exists(device) else { return }
        try lock(device.appendingPathComponent(".device-portal.lock"))
        var targets = [URL]()
        for name in self == .leave ? ["joined"] : ["joined", "owner"] {
            let profile = device.appendingPathComponent(name)
            guard try exists(profile) else { continue }
            for file in [".join-portal.lock", ".cluster.lock", ".issuer.lock", "host.lock"] {
                try lock(profile.appendingPathComponent(file))
            }
            if self == .layers {
                for cache in ["stage-cache", "model-cache"] {
                    let path = profile.appendingPathComponent(cache)
                    if try exists(path) { targets.append(path) }
                }
            } else {
                targets.append(profile)
            }
        }
        let token = device.appendingPathComponent("admin.token")
        if self == .factory, try exists(token, directory: false) { targets.append(token) }
        if self == .leave && targets.isEmpty { throw Self.failure("No joined profile on this Mac.") }
        for target in targets { try FileManager.default.removeItem(at: target) }
    }
}
