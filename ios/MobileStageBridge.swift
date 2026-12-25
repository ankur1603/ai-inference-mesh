#if MESH_ENROLLMENT_NATIVE
import Foundation
import MeshEnrollmentNative

enum MobileStageBridge {
    private struct Reply: Decodable {
        let address: String?
        let error: String?
    }

    struct Failure: LocalizedError {
        let message: String
        var errorDescription: String? { message }
    }

    static func start(membership: URL, assignment: URL, endpoint: URL, id: String,
                      singleRequestDeadline: Date?) throws -> String {
        let deadline = singleRequestDeadline.map { Int64($0.timeIntervalSince1970) } ?? 0
        let raw = membership.path.withCString { membership in
            assignment.path.withCString { assignment in
                endpoint.path.withCString { endpoint in
                    id.withCString { id in
                        MeshStageStart(UnsafeMutablePointer(mutating: membership),
                                       UnsafeMutablePointer(mutating: assignment),
                                       UnsafeMutablePointer(mutating: endpoint),
                                       UnsafeMutablePointer(mutating: id), deadline)
                    }
                }
            }
        }
        guard let raw else { throw Failure(message: "Mesh stage returned no response.") }
        defer { MeshEnrollmentFree(raw) }
        let reply = try JSONDecoder().decode(Reply.self, from: Data(String(cString: raw).utf8))
        if let address = reply.address { return address }
        throw Failure(message: reply.error ?? "Could not start the mobile stage.")
    }

    static func wait(id: String) -> Bool {
        id.withCString { MeshStageWait(UnsafeMutablePointer(mutating: $0)) != 0 }
    }

    static func stop(id: String) {
        id.withCString { MeshStageStop(UnsafeMutablePointer(mutating: $0)) }
    }
}
#endif
