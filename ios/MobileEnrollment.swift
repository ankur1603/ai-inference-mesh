#if MESH_ENROLLMENT_NATIVE
import Foundation
import MeshEnrollmentNative
import SwiftUI
import UniformTypeIdentifiers

struct MeshTermsPage: View {
    private struct Document: Decodable {
        struct Section: Decodable {
            let title: String
            let body: String
        }

        let title: String
        let notice: String
        let sections: [Section]
    }

    @State private var documents: [Document] = []

    var body: some View {
        List {
            if documents.isEmpty {
                Text("The terms are unavailable.")
            }
            ForEach(documents, id: \.title) { document in
                Section(document.title) {
                    if !document.notice.isEmpty {
                        Text(document.notice).foregroundStyle(.secondary)
                    }
                    ForEach(document.sections, id: \.title) { section in
                        VStack(alignment: .leading, spacing: 6) {
                            Text(section.title).font(.headline)
                            Text(section.body)
                        }
                    }
                }
            }
        }
        .navigationTitle("Terms and usage")
        .navigationBarTitleDisplayMode(.inline)
        .task {
            guard let raw = MeshTermsDocument() else { return }
            defer { MeshEnrollmentFree(raw) }
            documents = (try? JSONDecoder().decode([Document].self, from: Data(String(cString: raw).utf8))) ?? []
        }
    }
}

struct MobileMembership: Decodable {
    let cluster: String
    let clusterName: String
    let catalogKey: Data
    let device: String
    let state: String
    let requesterOnly: Bool

    enum CodingKeys: String, CodingKey {
        case cluster, device, state
        case clusterName = "cluster_name"
        case catalogKey = "catalog_key"
        case requesterOnly = "requester_only"
    }

    init(from decoder: Decoder) throws {
        let values = try decoder.container(keyedBy: CodingKeys.self)
        cluster = try values.decode(String.self, forKey: .cluster)
        clusterName = try values.decode(String.self, forKey: .clusterName)
        catalogKey = try values.decodeIfPresent(Data.self, forKey: .catalogKey) ?? Data()
        device = try values.decode(String.self, forKey: .device)
        state = try values.decode(String.self, forKey: .state)
        requesterOnly = try values.decodeIfPresent(Bool.self, forKey: .requesterOnly) ?? false
    }

    var description: String {
        switch state {
        case "unsubmitted": return "Invite imported. Submit the join request."
        case "pending": return "Waiting for approval from the cluster owner."
        case "approved": return "Enrolled in \(clusterName)."
        case "rejected": return "The cluster owner declined this request."
        case "install_required": return "Approved. Refresh to finish installing membership."
        default: return state
        }
    }
}

actor MobileEnrollment {
    static let membershipDirectory = URL.applicationSupportDirectory.appendingPathComponent("MeshMembership")
    private struct Response: Decodable {
        let enrollment: MobileMembership?
        let error: String?
    }

    private struct Failure: LocalizedError {
        let message: String
        var errorDescription: String? { message }
    }

    private let directory: URL

    init(directory: URL = MobileEnrollment.membershipDirectory) {
        self.directory = directory
    }

    func read() throws -> MobileMembership? {
        guard FileManager.default.fileExists(atPath: directory.appendingPathComponent("enrollment.json").path) else { return nil }
        return try directory.path.withCString { try decode(MeshEnrollmentRead(UnsafeMutablePointer(mutating: $0))) }
    }

    func begin(invite: URL, cluster: String, name: String) throws -> MobileMembership {
        let raw = try readStageMetadata(from: invite, limit: 128 << 10)
        return try begin(raw: raw, cluster: cluster, name: name)
    }

    func preview(raw: Data, cluster: String) throws -> MobileMembership {
        try cluster.withCString { id in
            try raw.withUnsafeBytes { bytes in
                try decode(MeshEnrollmentPreviewRequester(UnsafeMutablePointer(mutating: id),
                    UnsafeMutableRawPointer(mutating: bytes.baseAddress), Int32(bytes.count)))
            }
        }
    }

    func begin(raw: Data, cluster: String, name: String) throws -> MobileMembership {
        return try directory.path.withCString { dir in
            try cluster.withCString { trusted in
                try name.withCString { label in
                    try raw.withUnsafeBytes { bytes in
                        try decode(MeshEnrollmentBegin(
                            UnsafeMutablePointer(mutating: dir), UnsafeMutablePointer(mutating: trusted),
                            UnsafeMutablePointer(mutating: label), UnsafeMutableRawPointer(mutating: bytes.baseAddress),
                            Int32(bytes.count)
                        ))
                    }
                }
            }
        }
    }

    func advance() throws -> MobileMembership {
        try directory.path.withCString { try decode(MeshEnrollmentAdvance(UnsafeMutablePointer(mutating: $0))) }
    }

    struct Query: Decodable {
        let models: [String]?
        let text: String?
        let error: String?
    }

    func query(model: String = "", prompt: String = "") throws -> Query {
        let raw = directory.path.withCString { dir in
            model.withCString { alias in
                prompt.withCString { message in
                    MeshRequesterQuery(UnsafeMutablePointer(mutating: dir),
                                       UnsafeMutablePointer(mutating: alias), UnsafeMutablePointer(mutating: message))
                }
            }
        }
        guard let raw else { throw Failure(message: "Mesh returned no response.") }
        defer { MeshEnrollmentFree(raw) }
        let reply = try JSONDecoder().decode(Query.self, from: Data(String(cString: raw).utf8))
        if let message = reply.error { throw Failure(message: message) }
        return reply
    }

    func probe(peer: String, model: String, bundle: String) throws -> MobileMembership {
        try directory.path.withCString { dir in
            try peer.withCString { address in
                try model.withCString { alias in
                    try bundle.withCString { digest in
                        try decode(MeshEnrollmentProbe(
                            UnsafeMutablePointer(mutating: dir), UnsafeMutablePointer(mutating: address),
                            UnsafeMutablePointer(mutating: alias), UnsafeMutablePointer(mutating: digest)
                        ))
                    }
                }
            }
        }
    }

    private func decode(_ raw: UnsafeMutablePointer<CChar>?) throws -> MobileMembership {
        guard let raw else { throw Failure(message: "Mesh enrollment returned no response.") }
        defer { MeshEnrollmentFree(raw) }
        let response = try JSONDecoder().decode(Response.self, from: Data(String(cString: raw).utf8))
        if let value = response.enrollment { return value }
        throw Failure(message: response.error ?? "Mesh enrollment failed.")
    }
}

struct MobileEnrollmentControls: View {
    private struct Join {
        let raw: Data
        let membership: MobileMembership
    }

    @Binding var joinURL: URL?
    @Binding var requesterOnly: Bool
    @State private var enrollment = MobileEnrollment()
    @State private var membership: MobileMembership?
    @State private var join: Join?
    @State private var clusterID = ""
    @State private var name = "iOS worker"
    @State private var picking = false
    @State private var busy = false
    @State private var error: String?

    var body: some View {
        Section("Cluster enrollment") {
            if let membership {
                Text(membership.description)
                if membership.state == "approved" {
                    if membership.requesterOnly {
                        MeshRequesterControls(enrollment: enrollment)
                    } else {
                        ShareLink(item: membership.device) { Label("Share worker ID", systemImage: "square.and.arrow.up") }
                    }
                }
                if membership.state != "approved" && membership.state != "rejected" {
                    Button(membership.state == "unsubmitted" ? "Submit join request" : "Refresh approval") {
                        perform { try await enrollment.advance() }
                    }
                    .disabled(busy)
                }
            } else if let join {
                Text("Join \(join.membership.clusterName) as a requester.")
                NavigationLink("Read the license and acceptable use policy") { MeshTermsPage() }
                Button("Join mesh") {
                    perform {
                        let enrolled = try await enrollment.begin(raw: join.raw, cluster: join.membership.cluster, name: "iPhone requester")
                        membership = enrolled
                        return try await enrollment.advance()
                    }
                }
                .disabled(busy)
                Button("Cancel join") { self.join = nil }
                    .disabled(busy)
            } else {
                PasteButton(payloadType: String.self) { items in
                    guard let value = items.first,
                          let url = URL(string: value.trimmingCharacters(in: .whitespacesAndNewlines)) else {
                        error = "Invalid Mesh join link."
                        return
                    }
                    joinURL = url
                }
                .disabled(busy)
                TextField("Trusted cluster ID", text: $clusterID)
                    .autocorrectionDisabled()
                    .textInputAutocapitalization(.never)
                TextField("Device name", text: $name)
                Button("Import LAN invite…") { picking = true }
                    .disabled(busy || clusterID.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
            }
            if let error { Text(error).foregroundStyle(.red) }
        }
        .onChange(of: membership?.requesterOnly) { role in
            requesterOnly = role ?? false
        }
        .onChange(of: join != nil) { pending in
            if membership == nil { requesterOnly = pending }
        }
        .task(id: joinURL) {
            guard let link = joinURL else { return }
            defer { if joinURL == link { joinURL = nil } }
            do {
                if let current = try await enrollment.read() {
                    membership = current
                    error = "This phone already belongs to \(current.clusterName)."
                    return
                }
                guard link.scheme == "meshworker", link.host == "join", link.path.isEmpty,
                      link.user == nil, link.port == nil, link.query == nil, let fragment = link.fragment,
                      fragment.utf8.count <= 176_000,
                      let separator = fragment.firstIndex(of: ".") else {
                    error = "Invalid Mesh join link."
                    return
                }
                let id = String(fragment[..<separator])
                var encoded = String(fragment[fragment.index(after: separator)...])
                    .replacingOccurrences(of: "-", with: "+")
                    .replacingOccurrences(of: "_", with: "/")
                encoded += String(repeating: "=", count: (4 - encoded.count % 4) % 4)
                guard let raw = Data(base64Encoded: encoded), raw.count <= 128 << 10 else {
                    error = "Invalid Mesh join link."
                    return
                }
                let preview = try await enrollment.preview(raw: raw, cluster: id)
                error = nil
                join = Join(raw: raw, membership: preview)
            } catch {
                self.error = error.localizedDescription
            }
        }
        .fileImporter(isPresented: $picking, allowedContentTypes: [.data]) { selection in
            switch selection {
            case .success(let url):
                perform { try await enrollment.begin(invite: url, cluster: clusterID, name: name) }
            case .failure(let error):
                self.error = error.localizedDescription
            }
        }
        .task {
            #if DEBUG && targetEnvironment(simulator)
            if ProcessInfo.processInfo.arguments.contains("--enrollment-fixture") {
                await runFixture()
                return
            }
            #endif
            do { membership = try await enrollment.read() }
            catch { self.error = error.localizedDescription }
        }
    }

    #if DEBUG && targetEnvironment(simulator)
    private func runFixture() async {
        let fixture = URL.documentsDirectory.appendingPathComponent("EnrollmentFixture")
        let status = fixture.appendingPathComponent("status")
        do {
            let client = MobileEnrollment(directory: fixture.appendingPathComponent("membership"))
            let trusted = try String(contentsOf: fixture.appendingPathComponent("cluster-id"), encoding: .utf8)
            let invite = fixture.appendingPathComponent("invite.json")
            let imported: MobileMembership
            if let existing = try await client.read() {
                imported = existing
            } else {
                imported = try await client.begin(invite: invite, cluster: trusted, name: "Simulator worker")
            }
            membership = imported
            for _ in 0..<40 {
                let next = try await client.advance()
                membership = next
                if next.state == "approved" {
                    let address = try String(contentsOf: fixture.appendingPathComponent("peer-address"), encoding: .utf8)
                    _ = try await client.probe(peer: address, model: "enrollment-peer", bundle: "fixture")
                    try "authenticated".write(to: status, atomically: true, encoding: .utf8)
                    return
                }
                try next.state.write(to: status, atomically: true, encoding: .utf8)
                if next.state == "rejected" { return }
                try await Task.sleep(nanoseconds: 500_000_000)
            }
            throw URLError(.timedOut)
        } catch {
            self.error = error.localizedDescription
            try? error.localizedDescription.write(to: fixture.appendingPathComponent("error"), atomically: true, encoding: .utf8)
        }
    }
    #endif

    private func perform(_ operation: @escaping () async throws -> MobileMembership) {
        busy = true
        error = nil
        Task { @MainActor in
            defer { busy = false }
            do { membership = try await operation() }
            catch { self.error = error.localizedDescription }
        }
    }
}

private struct MeshRequesterControls: View {
    let enrollment: MobileEnrollment
    @State private var models: [String] = []
    @State private var model = ""
    @State private var prompt = ""
    @State private var output = ""
    @State private var busy = false

    var body: some View {
        if models.isEmpty {
            Button("Find available models") { refresh() }
                .disabled(busy)
        } else {
            Picker("Model", selection: $model) {
                ForEach(models, id: \.self) { Text($0).tag($0) }
            }
            TextField("Ask Mesh", text: $prompt, axis: .vertical)
            Button("Send") {
                let selected = model
                let message = prompt
                perform {
                    let reply = try await enrollment.query(model: selected, prompt: message)
                    output = reply.text ?? "The model returned an empty response."
                }
            }
            .disabled(busy || prompt.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
            Button("Refresh models") { refresh() }.disabled(busy)
        }
        if busy { ProgressView() }
        if !output.isEmpty { Text(output).textSelection(.enabled) }
    }

    private func refresh() {
        perform {
            let reply = try await enrollment.query()
            models = reply.models ?? []
            if !models.contains(model) { model = models.first ?? "" }
            if models.isEmpty { output = "The cluster catalog has no text models." }
        }
    }

    private func perform(_ operation: @escaping () async throws -> Void) {
        busy = true
        output = ""
        Task { @MainActor in
            defer { busy = false }
            do { try await operation() }
            catch { output = error.localizedDescription }
        }
    }
}
#endif
