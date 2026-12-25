import CryptoKit
import Foundation
import Security

/// Trust inputs must come from the already trusted enrollment state.
/// The simulator injects them separately from the download endpoint.
struct StageAssignmentTrust: Decodable {
    let cluster: String
    let catalogKey: Data
    let device: String
    let model: String?

    enum CodingKeys: String, CodingKey {
        case cluster, device, model
        case catalogKey = "catalog_key"
    }
}

enum StageAssignmentError: LocalizedError {
    case untrustedSigner
    case signature
    case unauthorized
    case expired
    case source
    case weightBudget

    var errorDescription: String? {
        switch self {
        case .untrustedSigner: return "The catalog key does not match the trusted cluster."
        case .signature: return "The stage assignment signature is invalid."
        case .unauthorized: return "The stage assignment is for a different cluster, model, or device."
        case .expired: return "The stage assignment has expired or has an invalid expiry."
        case .source: return "The signed stage source is invalid."
        case .weightBudget: return "This stage exceeds the 256 MiB iPhone weight budget."
        }
    }
}

struct StageAssignment: Decodable {
    let version: Int
    let cluster: String
    let revision: UInt64
    let device: String
    let model: String
    let expires: Int64
    let source: URL
    let sourceCA: Data?
    let artifact: StageArtifact

    enum CodingKeys: String, CodingKey {
        case version, cluster, revision, device, model, expires, source, artifact
        case sourceCA = "source_ca"
    }

    private struct Envelope: Decodable {
        let payload: Data
        let signature: Data
    }

    static func verify(raw: Data, trust: StageAssignmentTrust, now: Date = Date(),
                       allowLoopback: Bool = false) throws -> Self {
        let fingerprint = SHA256.hash(data: trust.catalogKey).map { String(format: "%02x", $0) }.joined()
        guard fingerprint == trust.cluster,
              let key = try? Curve25519.Signing.PublicKey(rawRepresentation: trust.catalogKey) else {
            throw StageAssignmentError.untrustedSigner
        }
        guard raw.count <= 32 << 10 else { throw StageAssignmentError.unauthorized }
        let envelope = try JSONDecoder().decode(Envelope.self, from: raw)
        var message = Data("mlx-mesh-mobile-stage-v1\u{0}".utf8)
        message.append(envelope.payload)
        guard key.isValidSignature(envelope.signature, for: message) else {
            throw StageAssignmentError.signature
        }
        let assignment = try JSONDecoder().decode(Self.self, from: envelope.payload)
        guard assignment.version == 1, assignment.revision > 0,
              assignment.cluster == trust.cluster,
              assignment.device == trust.device, !assignment.model.isEmpty,
              trust.model.map({ assignment.model == $0 }) ?? true else {
            throw StageAssignmentError.unauthorized
        }
        let expires = Date(timeIntervalSince1970: TimeInterval(assignment.expires))
        guard expires > now, expires.timeIntervalSince(now) <= 16 * 60 else {
            throw StageAssignmentError.expired
        }
        let artifact = try assignment.artifact.validated()
        let source = assignment.source
        guard source.host?.isEmpty == false, source.user == nil, source.password == nil,
              source.fragment == nil, source.query == nil, source.lastPathComponent == artifact.name,
              source.scheme == "https" || (allowLoopback && source.scheme == "http" && source.host == "127.0.0.1") else {
            throw StageAssignmentError.source
        }
        if let der = assignment.sourceCA,
           source.scheme != "https" || der.count > 4 << 10 || SecCertificateCreateWithData(nil, der as CFData) == nil {
            throw StageAssignmentError.source
        }
        return assignment
    }
}
