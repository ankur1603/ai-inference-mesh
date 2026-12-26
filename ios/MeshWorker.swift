import SwiftUI
import UniformTypeIdentifiers

@main
struct MeshWorker: App {
    @State private var result = "Select a Mesh stage manifest."
    @State private var picking = false
    @State private var running = false
    #if MESH_ENROLLMENT_NATIVE
    @State private var joinURL: URL?
    @State private var requesterOnly = false
    #endif
    #if MESH_STAGE_NATIVE
    @Environment(\.scenePhase) private var scenePhase
    @State private var stageTask: Task<Void, Never>?
    @State private var servingStatus = "Import a signed assignment from the cluster owner."
    #endif
    #if MESH_STAGE_NATIVE && MESH_ENROLLMENT_NATIVE
    @StateObject private var backgroundJob = BackgroundStageJob()
    @State private var assignment: StageAssignment?
    @State private var assignmentBytes: Data?
    @State private var importingAssignment = false
    @State private var readingAssignment = false
    #endif
    #if DEBUG && MESH_STAGE_NATIVE && targetEnvironment(simulator)
    @State private var startedFixture = false
    #endif
    #if MESH_STAGE_NATIVE
    @State private var artifact: StageArtifact?
    @State private var choosingManifest = true
    #endif

    var body: some Scene {
        WindowGroup {
            NavigationStack {
                List {
                    #if MESH_ENROLLMENT_NATIVE
                    NavigationLink("Terms and usage") { MeshTermsPage() }
                    MobileEnrollmentControls(joinURL: $joinURL, requesterOnly: $requesterOnly)
                    #endif
                    #if MESH_STAGE_NATIVE && MESH_ENROLLMENT_NATIVE
                    if !requesterOnly {
                    Section("Serve an assigned stage") {
                        if let assignment {
                            Text("\(assignment.model) · Stage \(assignment.artifact.rank + 1) of \(assignment.artifact.stages)")
                            Text("Layers \(assignment.artifact.start)–\(assignment.artifact.end - 1) · \(ByteCountFormatter.string(fromByteCount: Int64(assignment.artifact.bytes), countStyle: .file))")
                        }
                        Text(backgroundJob.status ?? servingStatus)
                        Button("Import signed assignment…") { importingAssignment = true }
                            .disabled(stageTask != nil || backgroundJob.active || readingAssignment || running)
                            .fileImporter(isPresented: $importingAssignment, allowedContentTypes: [.json]) { selection in
                                importAssignment(selection)
                            }
                        if backgroundJob.active {
                            Button("Stop background job") { backgroundJob.stop() }
                        } else if stageTask != nil {
                            Button("Stop serving") { stopServing("Serving stopped.") }
                        } else if let assignmentBytes {
                            Button("Start serving") { startServing(assignmentBytes) }
                                .disabled(scenePhase != .active || running || readingAssignment)
                            if #available(iOS 26.0, *) {
                                Button("Start background job") { backgroundJob.start(assignmentBytes) }
                                    .disabled(scenePhase != .active || running || readingAssignment)
                            }
                        }
                    }
                    }
                    #endif
                    #if DEBUG || !MESH_ENROLLMENT_NATIVE
                    Section("Stage execution") {
                        #if MESH_STAGE_NATIVE
                        Text(result)
                        Button("Select stage manifest…") {
                            choosingManifest = true
                            picking = true
                        }
                        .disabled(running || stageTask != nil || backgroundJobActive)
                        if artifact != nil {
                            Button("Verify and run stage…") {
                                choosingManifest = false
                                picking = true
                            }
                            .disabled(running || stageTask != nil || backgroundJobActive)
                        }
                        #else
                        Text("Build the native stage runtime to test a model.")
                        #endif
                    }
                    #endif
                }
                .navigationTitle("Mesh Worker")
                #if MESH_ENROLLMENT_NATIVE
                .onOpenURL { joinURL = $0 }
                #endif
                #if DEBUG && MESH_STAGE_NATIVE && targetEnvironment(simulator)
                .task(id: scenePhase) {
                    let args = ProcessInfo.processInfo.arguments
                    guard scenePhase == .active, !startedFixture, !running,
                          stageTask == nil, !backgroundJobActive else { return }
                    #if MESH_ENROLLMENT_NATIVE
                    if args.contains("--serving-fixture") {
                        startedFixture = true
                        let directory = URL.documentsDirectory.appendingPathComponent("StageFixture")
                        do {
                            let raw = try readStageMetadata(from: directory.appendingPathComponent("import.assignment.json"), limit: 32 << 10)
                            let membership = directory.deletingLastPathComponent().appendingPathComponent("EnrollmentFixture/membership")
                            let deadline = args.contains("--single-request-fixture") ? Date.now.addingTimeInterval(45) : nil
                            startServing(raw, membership: membership, fixtureErrors: directory, singleRequestDeadline: deadline)
                        } catch {
                            try? error.localizedDescription.write(to: directory.appendingPathComponent("error"), atomically: true, encoding: .utf8)
                        }
                        return
                    }
                    #endif
                    guard let flag = args.firstIndex(of: "--stage-fixture"),
                          let raw = args.dropFirst(flag + 1).first,
                          let source = URL(string: raw) else { return }
                    startedFixture = true
                    running = true
                    result = "Running the local stage test fixture…"
                    let directory = URL.documentsDirectory.appendingPathComponent("StageFixture")
                    let enrolled = args.contains("--enrolled-stage-fixture")
                    stageTask = Task { @MainActor in
                        defer {
                            stageTask = nil
                            running = false
                        }
                        let work = Task.detached {
                            try await StageServing.runFixture(directory: directory, source: source, enrolled: enrolled)
                        }
                        do {
                            try await withTaskCancellationHandler {
                                try await work.value
                            } onCancel: {
                                work.cancel()
                            }
                            if !Task.isCancelled { result = "Stage fixture stopped." }
                        } catch {
                            guard !Task.isCancelled else { return }
                            result = error.localizedDescription
                            try? result.write(to: directory.appendingPathComponent("error"), atomically: true, encoding: .utf8)
                        }
                    }
                }
                #endif
                #if MESH_STAGE_NATIVE
                .onChange(of: scenePhase) { phase in
                    if phase == .background { stopServing("Stage stopped when Mesh left the foreground.") }
                }
                #endif
                #if MESH_STAGE_NATIVE && (DEBUG || !MESH_ENROLLMENT_NATIVE)
                .fileImporter(
                    isPresented: $picking,
                    allowedContentTypes: choosingManifest ? [.json] : [UTType(filenameExtension: "gguf") ?? .data]
                ) { selection in
                    switch selection {
                    case .success(let url):
                        if choosingManifest { selectManifest(url) }
                        else if let artifact { runStage(url, artifact: artifact) }
                    case .failure(let error):
                        result = error.localizedDescription
                    }
                }
                #endif
            }
        }
    }

    #if MESH_STAGE_NATIVE
    private var backgroundJobActive: Bool {
        #if MESH_ENROLLMENT_NATIVE
        backgroundJob.active
        #else
        false
        #endif
    }

    private func stopServing(_ status: String) {
        guard let stageTask else { return }
        stageTask.cancel()
        servingStatus = status
    }

    #if MESH_ENROLLMENT_NATIVE
    private func importAssignment(_ selection: Result<URL, Error>) {
        backgroundJob.clearStatus()
        readingAssignment = true
        Task { @MainActor in
            defer { readingAssignment = false }
            do {
                let raw = try readStageMetadata(from: selection.get(), limit: 32 << 10)
                assignment = try await StageServing.authorize(raw)
                assignmentBytes = raw
                servingStatus = "Assignment verified. Start serving to download this stage."
            } catch {
                assignment = nil
                assignmentBytes = nil
                servingStatus = error.localizedDescription
            }
        }
    }

    private func startServing(_ raw: Data, membership: URL = MobileEnrollment.membershipDirectory,
                              fixtureErrors: URL? = nil, singleRequestDeadline: Date? = nil) {
        guard scenePhase == .active, stageTask == nil, !backgroundJob.active, !running else { return }
        backgroundJob.clearStatus()
        servingStatus = "Downloading and verifying the assigned stage…"
        let ready = AsyncStream<Void>.makeStream(bufferingPolicy: .bufferingNewest(1))
        stageTask = Task { @MainActor in
            let updates = Task { @MainActor in
                for await _ in ready.stream where stageTask?.isCancelled == false {
                    servingStatus = "Serving the assigned stage."
                }
            }
            defer {
                updates.cancel()
                stageTask = nil
            }
            let work = Task.detached {
                defer { ready.continuation.finish() }
                return try await StageServing.run(raw, membership: membership, allowLoopback: fixtureErrors != nil,
                                                  singleRequestDeadline: singleRequestDeadline) {
                    ready.continuation.yield(())
                }
            }
            do {
                let completed = try await withTaskCancellationHandler {
                    try await work.value
                } onCancel: {
                    ready.continuation.finish()
                    work.cancel()
                }
                if singleRequestDeadline != nil, let fixtureErrors {
                    if !completed {
                        throw MobileStageBridge.Failure(message: "The single-request fixture ended before completion.")
                    }
                    try "completed".write(to: fixtureErrors.appendingPathComponent("completed"),
                                          atomically: true, encoding: .utf8)
                }
                if !Task.isCancelled { servingStatus = "Serving ended. Check the assignment expiry before restarting." }
            } catch {
                guard !Task.isCancelled else { return }
                servingStatus = error.localizedDescription
                if let fixtureErrors {
                    try? servingStatus.write(to: fixtureErrors.appendingPathComponent("error"), atomically: true, encoding: .utf8)
                }
            }
        }
    }
    #endif

    private func selectManifest(_ url: URL) {
        do {
            let selected = try StageArtifact.read(from: url)
            artifact = selected
            result = "Stage \(selected.rank + 1) of \(selected.stages) · Select \(selected.name)."
        } catch {
            artifact = nil
            result = error.localizedDescription
        }
    }

    private func runStage(_ url: URL, artifact: StageArtifact) {
        let probe = StageProbe()
        running = true
        result = "Verifying and evaluating stage…"
        Task { @MainActor in
            defer { running = false }
            do {
                result = try await probe.run(artifact: artifact, file: url)
            } catch {
                result = error.localizedDescription
            }
        }
    }
    #endif
}
