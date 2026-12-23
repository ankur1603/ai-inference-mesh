import SwiftUI
import UniformTypeIdentifiers

@main
struct MeshWorker: App {
    @State private var result = "Select an exported Mesh middle-stage GGUF."
    @State private var picking = false
    @State private var running = false

    var body: some Scene {
        WindowGroup {
            NavigationStack {
                List {
                    Section("Stage execution") {
                        #if MESH_STAGE_NATIVE
                        Text(result)
                        Button("Run stage test…") { picking = true }
                            .disabled(running)
                        #else
                        Text("Build the native stage runtime to test a model.")
                        #endif
                    }
                }
                .navigationTitle("Mesh Worker")
                #if MESH_STAGE_NATIVE
                .fileImporter(isPresented: $picking, allowedContentTypes: [UTType(filenameExtension: "gguf") ?? .data]) { selection in
                    switch selection {
                    case .success(let url): runStage(url)
                    case .failure(let error): result = error.localizedDescription
                    }
                }
                #endif
            }
        }
    }

    #if MESH_STAGE_NATIVE
    private func runStage(_ url: URL) {
        let probe = StageProbe()
        running = true
        result = "Loading and evaluating stage…"
        Task { @MainActor in
            defer { running = false }
            do {
                result = try await probe.run(file: url)
            } catch {
                result = error.localizedDescription
            }
        }
    }
    #endif
}
