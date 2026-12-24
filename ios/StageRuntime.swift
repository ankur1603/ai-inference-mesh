import Foundation

#if MESH_STAGE_NATIVE
import MeshStageNative

enum StageRuntimeError: LocalizedError {
    case invalidModel
    case invalidContext
    case invalidActivation
    case evaluationFailed(Int32)

    var errorDescription: String? {
        switch self {
        case .invalidModel: return "Could not load this Mesh stage GGUF file."
        case .invalidContext: return "Could not create the stage context."
        case .invalidActivation: return "The activation shape or values are invalid."
        case .evaluationFailed(let status): return "Stage evaluation failed (\(status))."
        }
    }
}

final class NativeMiddleStage {
    private let model: UnsafeMutableRawPointer
    let width: Int

    init(file: URL) throws {
        guard file.isFileURL,
              let loaded = file.path.withCString({ mesh_stage_load($0) }) else {
            throw StageRuntimeError.invalidModel
        }
        let width = Int(mesh_stage_hidden(loaded))
        guard (1...8192).contains(width), mesh_stage_is_middle(loaded) != 0 else {
            mesh_stage_unload(loaded)
            throw StageRuntimeError.invalidModel
        }
        model = loaded
        self.width = width
    }

    deinit { mesh_stage_unload(model) }

    func open(context: Int = 512, threads: Int = 2) throws -> NativeStageSession {
        guard (1...2048).contains(context), (1...8).contains(threads),
              let handle = mesh_stage_open(model, UInt32(context), Int32(threads)) else {
            throw StageRuntimeError.invalidContext
        }
        return NativeStageSession(stage: self, handle: handle, context: context)
    }
}

/// A session owns its own KV cache. Calls on a session must be serialized.
final class NativeStageSession {
    private let stage: NativeMiddleStage
    private let handle: UnsafeMutableRawPointer
    private let context: Int
    private(set) var position = 0
    private var failed = false

    fileprivate init(stage: NativeMiddleStage, handle: UnsafeMutableRawPointer, context: Int) {
        self.stage = stage
        self.handle = handle
        self.context = context
    }

    deinit { mesh_stage_close(handle) }

    /// Accept the same little-endian Float32 activations as the desktop worker.
    func forward(_ data: Data, tokenCount: Int) throws -> Data {
        guard !failed, tokenCount > 0, tokenCount <= context - position,
              data.count == tokenCount * stage.width * MemoryLayout<UInt32>.size else {
            throw StageRuntimeError.invalidActivation
        }
        let input: [Float] = data.withUnsafeBytes { bytes in
            stride(from: 0, to: bytes.count, by: 4).map { offset in
                Float(bitPattern: UInt32(littleEndian: bytes.loadUnaligned(fromByteOffset: offset, as: UInt32.self)))
            }
        }
        guard input.allSatisfy(\.isFinite) else { throw StageRuntimeError.invalidActivation }
        var output = [Float](repeating: 0, count: input.count)
        let status = input.withUnsafeBufferPointer { source in
            output.withUnsafeMutableBufferPointer { destination in
                mesh_stage_forward(handle, source.baseAddress, Int32(tokenCount), destination.baseAddress)
            }
        }
        guard status == 0, output.allSatisfy(\.isFinite) else {
            failed = true
            throw StageRuntimeError.evaluationFailed(status)
        }
        position += tokenCount
        return Self.encode(output)
    }

    static func encode(_ values: [Float]) -> Data {
        let words = values.map { $0.bitPattern.littleEndian }
        return words.withUnsafeBytes { Data($0) }
    }
}

actor StageProbe {
    func run(file: URL) throws -> String {
        let granted = file.startAccessingSecurityScopedResource()
        defer { if granted { file.stopAccessingSecurityScopedResource() } }
        return try evaluate(NativeMiddleStage(file: file))
    }

    func run(artifact: StageArtifact, file: URL) throws -> String {
        try artifact.withVerifiedCopy(of: file) { verified in
            let stage = try NativeMiddleStage(file: verified)
            guard stage.width == artifact.hidden else { throw StageArtifactError.wrongWidth }
            return try evaluate(stage, context: artifact.contextLimit)
        }
    }

    private func evaluate(_ stage: NativeMiddleStage, context: Int = 512) throws -> String {
        let service = MiddleStageIPC(stage: stage, context: context)
        _ = try service.execute(StageIPCFrame(header: StageIPCHeader(kind: "begin")))
        let input = NativeStageSession.encode((0..<stage.width).map { index in
            sin(Float(index) * 0.01) * 0.2
        })
        let request = StageIPCFrame(header: StageIPCHeader(kind: "forward", count: 1), payload: input)
        let first = try service.execute(request).payload
        let second = try service.execute(request).payload
        _ = try service.execute(StageIPCFrame(header: StageIPCHeader(kind: "end")))
        guard first != input, first != second else { throw StageRuntimeError.invalidActivation }
        return "Processed 2 tokens · \(stage.width) values per token"
    }
}
#endif
