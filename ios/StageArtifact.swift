import CryptoKit
import Foundation

enum StageArtifactError: LocalizedError {
    case invalidManifest
    case wrongFile
    case integrityMismatch
    case wrongWidth

    var errorDescription: String? {
        switch self {
        case .invalidManifest: return "This file does not describe a supported Mesh middle stage."
        case .wrongFile: return "Select the GGUF named in the stage manifest."
        case .integrityMismatch: return "The stage file size or checksum differs from the manifest."
        case .wrongWidth: return "The stage activation width differs from the manifest."
        }
    }
}

/// Local import metadata. Cluster assignment authorization is a separate step.
struct StageArtifact: Decodable {
    let version: Int
    let name: String
    let bytes: Int
    let sha256: String
    let bundle: String
    let config: String
    let rank: Int
    let stages: Int
    let start: Int
    let end: Int
    let layers: Int
    let hidden: Int
    let contextLimit: Int

    enum CodingKeys: String, CodingKey {
        case version, name, bytes, sha256, bundle, config, rank, stages, start, end, layers, hidden
        case contextLimit = "context_limit"
    }

    static func read(from url: URL) throws -> Self {
        let raw = try readStageMetadata(from: url, limit: 16 << 10)
        let manifest = try JSONDecoder().decode(Self.self, from: raw)
        return try manifest.validated()
    }

    func validated() throws -> Self {
        let manifest = self
        guard manifest.version == 1,
              (3...4096).contains(manifest.stages),
              (1..<(manifest.stages - 1)).contains(manifest.rank),
              (3...4096).contains(manifest.layers),
              manifest.stages <= manifest.layers,
              0 < manifest.start, manifest.start < manifest.end, manifest.end < manifest.layers,
              (1...8192).contains(manifest.hidden),
              (1...2048).contains(manifest.contextLimit),
              manifest.bytes > 0,
              manifest.name == URL(fileURLWithPath: manifest.name).lastPathComponent,
              !manifest.name.contains("\\"),
              manifest.name.hasSuffix(".gguf"),
              [manifest.sha256, manifest.bundle, manifest.config].allSatisfy(Self.validDigest) else {
            throw StageArtifactError.invalidManifest
        }
        return manifest
    }

    private static func validDigest(_ text: String) -> Bool {
        text.utf8.count == 64 && text.utf8.allSatisfy { (48...57).contains($0) || (97...102).contains($0) }
    }

    /// Copy to a private temporary directory so the runtime opens the same bytes
    /// that passed validation, even if the provider changes the original file.
    func withVerifiedCopy<Result>(of source: URL, use: (URL) throws -> Result) throws -> Result {
        guard source.lastPathComponent == name else { throw StageArtifactError.wrongFile }
        let access = source.startAccessingSecurityScopedResource()
        defer { if access { source.stopAccessingSecurityScopedResource() } }

        let files = FileManager.default
        let directory = files.temporaryDirectory.appendingPathComponent(UUID().uuidString, isDirectory: true)
        try files.createDirectory(at: directory, withIntermediateDirectories: false,
                                  attributes: [.posixPermissions: 0o700])
        defer { try? files.removeItem(at: directory) }
        let copy = directory.appendingPathComponent("stage.gguf")
        try writeVerifiedCopy(source, to: copy)
        return try use(copy)
    }

    private func writeVerifiedCopy(_ source: URL, to copy: URL) throws {
        let input = try FileHandle(forReadingFrom: source)
        defer { try? input.close() }
        guard FileManager.default.createFile(atPath: copy.path, contents: nil,
                                            attributes: [.posixPermissions: 0o600]) else {
            throw CocoaError(.fileWriteUnknown)
        }
        let output = try FileHandle(forWritingTo: copy)
        defer { try? output.close() }
        var digest = SHA256()
        var remaining = bytes
        while remaining > 0 {
            try Task.checkCancellation()
            guard let chunk = try input.read(upToCount: min(remaining, 1 << 20)), !chunk.isEmpty else {
                throw StageArtifactError.integrityMismatch
            }
            digest.update(data: chunk)
            try output.write(contentsOf: chunk)
            remaining -= chunk.count
        }
        guard try input.read(upToCount: 1)?.isEmpty != false,
              digest.finalize().map({ String(format: "%02x", $0) }).joined() == sha256 else {
            throw StageArtifactError.integrityMismatch
        }
    }
}


func readStageMetadata(from url: URL, limit: Int) throws -> Data {
    let access = url.startAccessingSecurityScopedResource()
    defer { if access { url.stopAccessingSecurityScopedResource() } }
    let handle = try FileHandle(forReadingFrom: url)
    defer { try? handle.close() }
    var raw = Data()
    while raw.count <= limit {
        guard let part = try handle.read(upToCount: limit + 1 - raw.count), !part.isEmpty else { break }
        raw.append(part)
    }
    guard raw.count <= limit else { throw StageArtifactError.invalidManifest }
    return raw
}
