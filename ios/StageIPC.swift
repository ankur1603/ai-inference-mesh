import Foundation

struct StageIPCHeader: Codable, Equatable {
    var kind: String
    var payloadBytes: Int?
    var count: Int?
    var sample: Bool?
    var prefill: Bool?
    var forcedToken: Int?
    var error: String?
    var stage: StageIPCIdentity?
    var sessionLimit: Int?

    enum CodingKeys: String, CodingKey {
        case kind, count, sample, prefill, error, stage
        case sessionLimit = "session_limit"
        case payloadBytes = "payload_bytes"
        case forcedToken = "forced_token"
    }
}

struct StageIPCIdentity: Codable, Equatable {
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
        case bundle, config, rank, stages, start, end, layers, hidden
        case contextLimit = "context_limit"
    }

    init(_ artifact: StageArtifact) {
        bundle = artifact.bundle
        config = artifact.config
        rank = artifact.rank
        stages = artifact.stages
        start = artifact.start
        end = artifact.end
        layers = artifact.layers
        hidden = artifact.hidden
        contextLimit = artifact.contextLimit
    }
}

enum StageIPCError: Error {
    case invalidFrame
    case truncatedFrame
    case invalidOperation
}

/// The private worker format uses a big-endian header length and a JSON header
/// followed by the little-endian Float32 activation bytes.
struct StageIPCFrame {
    private static let maxHeader = 2 << 20
    private static let maxPayload = 64 << 20

    var header: StageIPCHeader
    var payload = Data()

    func encoded() throws -> Data {
        guard payload.count <= Self.maxPayload else { throw StageIPCError.invalidFrame }
        var header = header
        header.payloadBytes = payload.count
        let json = try JSONEncoder().encode(header)
        guard !json.isEmpty, json.count <= Self.maxHeader else { throw StageIPCError.invalidFrame }
        var length = UInt32(json.count).bigEndian
        var frame = withUnsafeBytes(of: &length) { Data($0) }
        frame.append(json)
        frame.append(payload)
        return frame
    }

    static func read(from stream: FileHandle) throws -> Self? {
        guard let prefix = try readBytes(4, from: stream, allowEOF: true) else { return nil }
        let length = Int(prefix.withUnsafeBytes { UInt32(bigEndian: $0.loadUnaligned(as: UInt32.self)) })
        guard (1...maxHeader).contains(length),
              let json = try readBytes(length, from: stream) else { throw StageIPCError.invalidFrame }
        let header = try JSONDecoder().decode(StageIPCHeader.self, from: json)
        let count = header.payloadBytes ?? 0
        guard (0...maxPayload).contains(count),
              let payload = try readBytes(count, from: stream) else { throw StageIPCError.invalidFrame }
        return Self(header: header, payload: payload)
    }

    private static func readBytes(_ count: Int, from stream: FileHandle, allowEOF: Bool = false) throws -> Data? {
        var data = Data()
        while data.count < count {
            guard let part = try stream.read(upToCount: count - data.count), !part.isEmpty else {
                if allowEOF && data.isEmpty { return nil }
                throw StageIPCError.truncatedFrame
            }
            data.append(part)
        }
        return data
    }
}

#if MESH_STAGE_NATIVE
/// One service per private connection. The caller serializes operations.
/// A disconnected connection releases its session when it drops the service.
final class MiddleStageIPC {
    private enum State {
        case waiting
        case active(NativeStageSession)
        case finished
    }

    private let stage: NativeMiddleStage
    private let context: Int
    private var state = State.waiting

    init(stage: NativeMiddleStage, context: Int = 512) {
        self.stage = stage
        self.context = context
    }

    func serve(reading input: FileHandle, writing output: FileHandle, identity: StageIPCIdentity? = nil,
               onActivation: () -> Void = {}) throws {
        while let request = try StageIPCFrame.read(from: input) {
            if case .waiting = state, request.header.kind == "info", request.payload.isEmpty, let identity {
                let reply = StageIPCFrame(header: StageIPCHeader(kind: "info", stage: identity, sessionLimit: 1))
                try output.write(contentsOf: reply.encoded())
                return
            }
            let reply: StageIPCFrame
            do {
                reply = try execute(request)
            } catch {
                reply = StageIPCFrame(header: StageIPCHeader(kind: "error", error: "stage operation failed"))
            }
            try output.write(contentsOf: reply.encoded())
            if reply.header.kind == "activation" { onActivation() }
            if reply.header.kind == "error" || reply.header.kind == "ended" { return }
        }
    }

    func execute(_ request: StageIPCFrame) throws -> StageIPCFrame {
        do {
            switch (state, request.header.kind) {
            case (.waiting, "begin") where request.payload.isEmpty:
                state = .active(try stage.open(context: context))
                return StageIPCFrame(header: StageIPCHeader(kind: "ready"))
            case (.active(let session), "forward"):
                guard let count = request.header.count else { throw StageIPCError.invalidOperation }
                let output = try session.forward(request.payload, tokenCount: count)
                return StageIPCFrame(header: StageIPCHeader(
                    kind: "activation", count: count, sample: request.header.sample ?? false,
                    prefill: request.header.prefill ?? false, forcedToken: request.header.forcedToken
                ), payload: output)
            case (.active, "end") where request.payload.isEmpty:
                state = .finished
                return StageIPCFrame(header: StageIPCHeader(kind: "ended"))
            default:
                throw StageIPCError.invalidOperation
            }
        } catch {
            state = .finished
            throw error
        }
    }
}
#endif
