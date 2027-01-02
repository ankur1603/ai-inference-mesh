import Foundation
import Darwin

@main
struct RecoveryTests {
    static func main() throws {
        let files = FileManager.default
        let root = files.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? files.removeItem(at: root) }
        let device = root.appendingPathComponent("device")
        func path(_ name: String) -> URL { device.appendingPathComponent(name) }
        func exists(_ name: String) -> Bool { files.fileExists(atPath: path(name).path) }
        func seed(_ name: String) throws {
            try files.createDirectory(at: path(name).deletingLastPathComponent(), withIntermediateDirectories: true)
            try Data("test".utf8).write(to: path(name))
        }
        func refuse(_ mode: Recovery) {
            do { try mode.perform(device: device); fatalError("unsafe reset") } catch {}
        }
        let memberID = String(repeating: "a", count: 64)
        let ownedID = String(repeating: "b", count: 64)
        for name in ["hosted/owner/settings.json", "memberships/\(memberID)/joined/stage-cache/layer",
                     "owned/\(ownedID)/owner/portal-owner.json", "active-mesh",
                     "owner/portal-owner.json", "joined/enrollment.json", "owner/model-cache/model", "managed-wireguard/lease.json",
                     "joined/stage-cache/layer", "admin.token", "owner-backup/key", "../models/keep"] {
            try seed(name)
        }
        let fd = open(path(".device-portal.lock").path, O_CREAT | O_RDWR, 0o600)
        precondition(fd >= 0 && flock(fd, LOCK_EX) == 0)
        refuse(.factory)
        close(fd)
        try files.createSymbolicLink(at: path("owner/stage-cache"), withDestinationURL: root.appendingPathComponent("models"))
        refuse(.layers)
        precondition(exists("joined/stage-cache/layer"))
        try files.removeItem(at: path("owner/stage-cache"))
        try Recovery.layers.perform(device: device)
        precondition(!exists("owner/model-cache") && !exists("joined/stage-cache"))
        precondition(exists("owner/portal-owner.json") && exists("joined/enrollment.json"))
        try Recovery.leave.perform(device: device)
        precondition(!exists("joined") && exists("owner/portal-owner.json") && exists("admin.token"))
        try files.createSymbolicLink(at: path("joined"), withDestinationURL: root.appendingPathComponent("models"))
        refuse(.factory)
        try files.removeItem(at: path("joined"))
        try seed("joined/stage-cache/new")
        precondition(exists("managed-wireguard/lease.json"))
        let nested = open(path("memberships/\(memberID)/.device-portal.lock").path, O_CREAT | O_RDWR, 0o600)
        precondition(nested >= 0 && flock(nested, LOCK_EX) == 0)
        refuse(.factory)
        precondition(exists("hosted/owner/settings.json") && exists("active-mesh"))
        close(nested)
        try Recovery.factory.perform(device: device)
        precondition(!exists("managed-wireguard"))
        precondition(!exists("hosted") && !exists("memberships") && !exists("owned") && !exists("active-mesh"))
        precondition(!exists("owner") && !exists("joined") && !exists("admin.token"))
        precondition(exists("owner-backup/key") && exists("../models/keep"))
        try Recovery.factory.perform(device: device)
        let file = MeshTunnels.prefix + "home.plist"
        func definition(_ name: String, executable: String) throws -> Data {
            try PropertyListSerialization.data(fromPropertyList: [
                "Label": MeshTunnels.prefix + name,
                "ProgramArguments": [executable, "service", "run", "-name", name]
            ], format: .xml, options: 0)
        }
        let good = try definition("home", executable: MeshTunnels.base + "/home/mesh-vpn")
        let validated = try MeshTunnels.validate(file, data: good)
        precondition(validated == "home")
        let foreign = try definition("home", executable: "/tmp/mesh-vpn")
        precondition((try? MeshTunnels.validate(file, data: foreign)) == nil)
        precondition((try? MeshTunnels.validate("org.other.vpn.plist", data: good)) == nil)
        let bad = try definition("../bad", executable: MeshTunnels.base + "/../bad/mesh-vpn")
        precondition((try? MeshTunnels.validate(MeshTunnels.prefix + "../bad.plist", data: bad)) == nil)
        var services = ["home"]
        do {
            try MeshTunnels.remove([], list: { services }, run: { _ in fatalError("unconfirmed removal") })
            fatalError("accepted a changed list")
        } catch {}
        try seed("joined/wireguard/cluster/device.json")
        do {
            try Recovery.factory.perform(device: device) {
                try MeshTunnels.remove(["home"], list: { services }, run: { _ in throw Recovery.failure("cancel") })
            }
            fatalError("ignored cancellation")
        } catch {}
        precondition(exists("joined/wireguard/cluster/device.json"))
        try Recovery.layers.perform(device: device) { fatalError("layers removed tunnels") }
        try Recovery.factory.perform(device: device) {
            try MeshTunnels.remove(["home"], list: { services }, run: { names in
                precondition(names == ["home"] && exists("joined/wireguard/cluster/device.json"))
                services = []
            })
        }
        precondition(!exists("joined") && services.isEmpty)
        try MeshTunnels.remove([], list: { [] }, run: { _ in fatalError("unnecessary authorization") })

        // Exercise the shutdown order without administrator access or a real VPN.
        let dir = root.appendingPathComponent("home")
        try files.createDirectory(at: dir, withIntermediateDirectories: true)
        let fake = dir.appendingPathComponent("mesh-vpn")
        let fixture = #"""
        #!/bin/sh
        set -eu
        test "$1 $3 $4" = "service -name home"
        case "$2" in
            stop) touch stopped ;;
            remove) test -f stopped && mv home removed ;;
            *) exit 1 ;;
        esac
        """#
        try fixture.write(to: fake, atomically: true, encoding: .utf8)
        try files.setAttributes([.posixPermissions: 0o700], ofItemAtPath: fake.path)
        try files.setAttributes([.posixPermissions: 0o700], ofItemAtPath: dir.path)
        try files.setAttributes([.posixPermissions: 0o700], ofItemAtPath: root.path)
        let script = MeshTunnels.script.replacingOccurrences(of: MeshTunnels.base, with: root.path)
            .replacingOccurrences(of: "0:700", with: "\(getuid()):700")
        let test = Process()
        test.currentDirectoryURL = root
        test.executableURL = URL(fileURLWithPath: "/bin/sh")
        test.arguments = ["-c", script, "test-reset", "home"]
        try test.run()
        test.waitUntilExit()
        precondition(test.terminationStatus == 0 && exists("../removed/mesh-vpn"))
        print("Recovery checks passed")
    }
}
