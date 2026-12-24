import Foundation

@main
struct StageSmoke {
    static func main() async throws {
        let file = URL(fileURLWithPath: CommandLine.arguments[1])
        if CommandLine.arguments.dropFirst(2).first == "--verify-import" {
            do {
                let manifest = try StageArtifact.read(from: URL(fileURLWithPath: CommandLine.arguments[3]))
                print(try await StageProbe().run(artifact: manifest, file: file))
            } catch {
                try FileHandle.standardError.write(contentsOf: Data((error.localizedDescription + "\n").utf8))
                exit(1)
            }
            return
        }
        let stage = try NativeMiddleStage(file: file)
        if CommandLine.arguments.dropFirst(2).first == "--ipc" {
            try MiddleStageIPC(stage: stage).serve(reading: .standardInput, writing: .standardOutput)
            return
        }
        let input = NativeStageSession.encode((0..<stage.width).map { sin(Float($0) * 0.01) * 0.2 })
        let first = try stage.open(context: 128)
        do {
            _ = try first.forward(Data([0]), tokenCount: 1)
            fatalError("accepted a truncated activation")
        } catch StageRuntimeError.invalidActivation {}
        let nonFinite = NativeStageSession.encode([Float](repeating: .nan, count: stage.width))
        do {
            _ = try first.forward(nonFinite, tokenCount: 1)
            fatalError("accepted a non-finite activation")
        } catch StageRuntimeError.invalidActivation {}
        let prefill = try first.forward(input + input, tokenCount: 2)
        let decode = try first.forward(input, tokenCount: 1)
        let fresh = try stage.open(context: 128)
        let freshPrefill = try fresh.forward(input + input, tokenCount: 2)
        precondition(prefill.count == input.count * 2 && decode.count == input.count)
        precondition(prefill != input + input && prefill == freshPrefill)
        precondition(first.position == 3 && fresh.position == 2)
        print(try await StageProbe().run(file: file))
        print("Middle-stage smoke passed · validated Float32 activations and independent KV sessions")
    }

}
