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
        for name in ["owner/portal-owner.json", "joined/enrollment.json", "owner/model-cache/model",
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
        try Recovery.factory.perform(device: device)
        precondition(!exists("owner") && !exists("joined") && !exists("admin.token"))
        precondition(exists("owner-backup/key") && exists("../models/keep"))
        try Recovery.factory.perform(device: device)
        print("Recovery checks passed")
    }
}
