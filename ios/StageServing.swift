#if MESH_STAGE_NATIVE
import Darwin
import Foundation
import Security

enum StageServing {
    private final class ListenerLifetime: @unchecked Sendable {
        let id = UUID().uuidString
        private let lock = NSLock()
        private var sockets: Set<Int32> = []
        private var stopped = false
        private var failure: Error?
        private var completed = false
        private var forwarded = false

        func attach(_ descriptor: Int32) throws {
            lock.lock()
            defer { lock.unlock() }
            guard !stopped else { throw CancellationError() }
            sockets.insert(descriptor)
        }

        func detach(_ descriptor: Int32) {
            lock.lock()
            defer { lock.unlock() }
            sockets.remove(descriptor)
        }

        func stop() {
            lock.lock()
            defer { lock.unlock() }
            stopped = true
            #if MESH_ENROLLMENT_NATIVE
            MobileStageBridge.stop(id: id)
            #endif
            for socket in sockets { _ = shutdown(socket, SHUT_RDWR) }
        }

        func record(_ error: Error) {
            lock.lock()
            defer { lock.unlock() }
            if !stopped { failure = error }
        }

        func recordCompletion(_ success: Bool) {
            lock.lock()
            defer { lock.unlock() }
            completed = success
        }

        func firstActivation() -> Bool {
            lock.lock()
            defer { lock.unlock() }
            guard !stopped, !forwarded else { return false }
            forwarded = true
            return true
        }

        var isStopped: Bool {
            lock.lock()
            defer { lock.unlock() }
            return stopped
        }

        func result() throws -> Bool {
            lock.lock()
            defer { lock.unlock() }
            if let failure { throw failure }
            return completed
        }
    }

    #if MESH_ENROLLMENT_NATIVE
    static func authorize(_ raw: Data, membership: URL = MobileEnrollment.membershipDirectory,
                          allowLoopback: Bool = false) async throws -> StageAssignment {
        guard let approved = try await MobileEnrollment(directory: membership).read(),
              approved.state == "approved" else { throw StageAssignmentError.unauthorized }
        guard !approved.requesterOnly else { throw StageAssignmentError.unauthorized }
        let assignment = try StageAssignment.verify(raw: raw, trust: StageAssignmentTrust(
            cluster: approved.cluster, catalogKey: approved.catalogKey, device: approved.device, model: nil
        ), allowLoopback: allowLoopback)
        // Match the weight budget advertised by the mobile LAN enrollment.
        guard assignment.artifact.bytes <= 256 << 20 else { throw StageAssignmentError.weightBudget }
        return assignment
    }

    @discardableResult
    static func run(_ raw: Data, membership: URL = MobileEnrollment.membershipDirectory,
                    allowLoopback: Bool = false, singleRequestDeadline: Date? = nil,
                    onFirstActivation: @escaping @Sendable () -> Void = {},
                    onReady: @escaping @Sendable () -> Void) async throws -> Bool {
        let assignment = try await authorize(raw, membership: membership, allowLoopback: allowLoopback)
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        let files = FileManager.default
        try files.createDirectory(at: directory, withIntermediateDirectories: false, attributes: [.posixPermissions: 0o700])
        defer { try? files.removeItem(at: directory) }
        return try await serveAssignment(assignment, raw: raw, directory: directory, membership: membership,
                                         singleRequestDeadline: singleRequestDeadline,
                                         onFirstActivation: onFirstActivation, onReady: onReady)
    }
    #endif

    #if DEBUG && targetEnvironment(simulator)
    static func runFixture(directory: URL, source: URL, enrolled: Bool = false,
                           onReady: @escaping @Sendable () -> Void = {}) async throws {
        guard source.scheme == "http", source.host == "127.0.0.1", source.port != nil else {
            throw URLError(.unsupportedURL)
        }

        let membership = directory.deletingLastPathComponent().appendingPathComponent("EnrollmentFixture/membership")
        let trust: StageAssignmentTrust
        #if MESH_ENROLLMENT_NATIVE
        if enrolled {
            guard let approved = try await MobileEnrollment(directory: membership).read(),
                  approved.state == "approved" else { throw StageAssignmentError.unauthorized }
            trust = StageAssignmentTrust(cluster: approved.cluster, catalogKey: approved.catalogKey,
                                         device: approved.device, model: "ios-qwen3-fixture")
        } else {
            trust = try readTrust(directory)
        }
        #else
        guard !enrolled else { throw StageAssignmentError.unauthorized }
        trust = try readTrust(directory)
        #endif
        let assignmentURL = try await download(source.appendingPathComponent("stage.assignment.json"), limit: 32 << 10)
        defer { try? FileManager.default.removeItem(at: assignmentURL) }
        let raw = try readStageMetadata(from: assignmentURL, limit: 32 << 10)
        let assignment = try StageAssignment.verify(raw: raw, trust: trust, allowLoopback: true)
        guard assignment.source.host == source.host, assignment.source.port == source.port,
              assignment.source.scheme == source.scheme else { throw StageAssignmentError.source }

        _ = try await serveAssignment(assignment, raw: raw, directory: directory,
                                  membership: enrolled ? membership : nil, onReady: onReady)
    }

    private static func readTrust(_ directory: URL) throws -> StageAssignmentTrust {
        let file = directory.appendingPathComponent("trust.json")
        return try JSONDecoder().decode(StageAssignmentTrust.self, from: readStageMetadata(from: file, limit: 4 << 10))
    }
    #endif

    private static func serveAssignment(_ assignment: StageAssignment, raw: Data, directory: URL,
                                        membership: URL?, singleRequestDeadline: Date? = nil,
                                        onFirstActivation: @escaping @Sendable () -> Void = {},
                                        onReady: @escaping @Sendable () -> Void) async throws -> Bool {
        let manifest = assignment.artifact
        try Task.checkCancellation()
        let assignmentURL = directory.appendingPathComponent("active.assignment.json")
        try raw.write(to: assignmentURL, options: .atomic)
        defer { try? FileManager.default.removeItem(at: assignmentURL) }
        let temporary = try await download(assignment.source, limit: manifest.bytes, authority: assignment.sourceCA)
        defer { try? FileManager.default.removeItem(at: temporary) }
        let stageFile = directory.appendingPathComponent(manifest.name)
        try FileManager.default.moveItem(at: temporary, to: stageFile)
        defer { try? FileManager.default.removeItem(at: stageFile) }
        let lifetime = ListenerLifetime()
        return try await withTaskCancellationHandler {
            try Task.checkCancellation()
            return try manifest.withVerifiedCopy(of: stageFile) { verified in
                let stage = try NativeMiddleStage(file: verified)
                guard stage.width == manifest.hidden else { throw StageArtifactError.wrongWidth }
                return try listen(directory: directory, stage: stage, identity: StageIPCIdentity(manifest),
                           expires: Date(timeIntervalSince1970: TimeInterval(assignment.expires)),
                           membership: membership, assignment: assignmentURL, lifetime: lifetime,
                           singleRequestDeadline: singleRequestDeadline,
                           onFirstActivation: onFirstActivation, onReady: onReady)
            }
        } onCancel: {
            lifetime.stop()
        }
    }

    private final class StageDownloadDelegate: NSObject, URLSessionTaskDelegate {
        private let url: URL
        private let authority: Data?

        init(url: URL, authority: Data?) {
            self.url = url
            self.authority = authority
        }

        func urlSession(_ session: URLSession, task: URLSessionTask,
                        willPerformHTTPRedirection response: HTTPURLResponse,
                        newRequest request: URLRequest, completionHandler: @escaping (URLRequest?) -> Void) {
            completionHandler(nil)
        }

        func urlSession(_ session: URLSession, task: URLSessionTask, didReceive challenge: URLAuthenticationChallenge,
                        completionHandler: @escaping (URLSession.AuthChallengeDisposition, URLCredential?) -> Void) {
            guard let authority, challenge.protectionSpace.authenticationMethod == NSURLAuthenticationMethodServerTrust else {
                completionHandler(.performDefaultHandling, nil)
                return
            }
            guard let host = url.host, challenge.protectionSpace.host == host,
                  challenge.protectionSpace.port == (url.port ?? 443),
                  let trust = challenge.protectionSpace.serverTrust,
                  let ca = SecCertificateCreateWithData(nil, authority as CFData),
                  SecTrustSetPolicies(trust, SecPolicyCreateSSL(true, host as CFString)) == errSecSuccess,
                  SecTrustSetAnchorCertificates(trust, [ca] as CFArray) == errSecSuccess,
                  SecTrustSetAnchorCertificatesOnly(trust, true) == errSecSuccess,
                  SecTrustEvaluateWithError(trust, nil) else {
                completionHandler(.cancelAuthenticationChallenge, nil)
                return
            }
            completionHandler(.useCredential, URLCredential(trust: trust))
        }
    }

    private static func download(_ url: URL, limit: Int, authority: Data? = nil) async throws -> URL {
        let delegate = StageDownloadDelegate(url: url, authority: authority)
        let (bytes, response) = try await URLSession.shared.bytes(from: url, delegate: delegate)
        guard let http = response as? HTTPURLResponse, http.statusCode == 200, http.url == url,
              response.expectedContentLength <= Int64(limit) else { throw URLError(.badServerResponse) }

        let files = FileManager.default
        let file = files.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        guard files.createFile(atPath: file.path, contents: nil, attributes: [.posixPermissions: 0o600]) else {
            throw CocoaError(.fileWriteUnknown)
        }
        do {
            let output = try FileHandle(forWritingTo: file)
            defer { try? output.close() }
            var buffer = Data(capacity: 64 << 10)
            var remaining = limit
            for try await byte in bytes {
                guard remaining > 0 else { throw URLError(.dataLengthExceedsMaximum) }
                remaining -= 1
                buffer.append(byte)
                if buffer.count == 64 << 10 {
                    try Task.checkCancellation()
                    try output.write(contentsOf: buffer)
                    buffer.removeAll(keepingCapacity: true)
                }
            }
            try output.write(contentsOf: buffer)
            return file
        } catch {
            try? files.removeItem(at: file)
            throw error
        }
    }

    private static func listen(directory: URL, stage: NativeMiddleStage, identity: StageIPCIdentity,
                               expires: Date, membership: URL?, assignment: URL, lifetime: ListenerLifetime,
                               singleRequestDeadline: Date?, onFirstActivation: @escaping @Sendable () -> Void,
                               onReady: @escaping @Sendable () -> Void) throws -> Bool {
        let listener = socket(AF_INET, SOCK_STREAM, 0)
        guard listener >= 0 else { throw socketError() }
        defer { _ = close(listener) }
        var address = sockaddr_in()
        address.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
        address.sin_family = sa_family_t(AF_INET)
        address.sin_addr = in_addr(s_addr: UInt32(INADDR_LOOPBACK).bigEndian)
        var length = socklen_t(MemoryLayout<sockaddr_in>.size)
        let bound = withUnsafePointer(to: &address) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { bind(listener, $0, length) }
        }
        guard bound == 0, Darwin.listen(listener, 4) == 0,
              fcntl(listener, F_SETFL, O_NONBLOCK) == 0 else { throw socketError() }
        try lifetime.attach(listener)
        defer { lifetime.detach(listener) }
        let named = withUnsafeMutablePointer(to: &address) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { getsockname(listener, $0, &length) }
        }
        guard named == 0 else { throw socketError() }
        let port = UInt16(bigEndian: address.sin_port)
        let portFile = directory.appendingPathComponent("port")
        let endpoint = directory.appendingPathComponent("local-worker")
        let token: Data?
        let bridge = DispatchGroup()
        #if MESH_ENROLLMENT_NATIVE
        if let membership {
            var random = Data(count: 32)
            let status = random.withUnsafeMutableBytes { SecRandomCopyBytes(kSecRandomDefault, 32, $0.baseAddress!) }
            guard status == errSecSuccess else { throw StageAssignmentError.unauthorized }
            token = random
            let hex = random.map { String(format: "%02x", $0) }.joined()
            try "\(port) \(hex)".write(to: endpoint, atomically: true, encoding: .utf8)
            try FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: endpoint.path)
            // The private worker must be accepting connections while Go probes
            // its identity and starts the QUIC listener.
            DispatchQueue.global(qos: .userInitiated).async(group: bridge) {
                defer { lifetime.stop() }
                do {
                    _ = try MobileStageBridge.start(
                        membership: membership, assignment: assignment, endpoint: endpoint, id: lifetime.id,
                        singleRequestDeadline: singleRequestDeadline)
                    onReady()
                    lifetime.recordCompletion(MobileStageBridge.wait(id: lifetime.id))
                } catch {
                    lifetime.record(error)
                }
            }
        } else {
            token = nil
            try String(port).write(to: portFile, atomically: true, encoding: .utf8)
        }
        #else
        token = nil
        try String(port).write(to: portFile, atomically: true, encoding: .utf8)
        #endif
        defer {
            lifetime.stop()
            bridge.wait()
            try? FileManager.default.removeItem(at: portFile)
            try? FileManager.default.removeItem(at: endpoint)
        }
        while !lifetime.isStopped {
            // Darwin can leave accept blocked after shutdown of a listening socket.
            var readiness = pollfd(fd: listener, events: Int16(POLLIN), revents: 0)
            let readable = poll(&readiness, 1, 200)
            if readable == 0 || (readable < 0 && errno == EINTR) { continue }
            guard readable > 0 else { throw socketError() }
            let connection = accept(listener, nil, nil)
            if connection < 0 {
                if lifetime.isStopped { break }
                if errno == EINTR || errno == EWOULDBLOCK { continue }
                throw socketError()
            }
            defer { _ = close(connection) }
            guard Date() < expires else { return false }
            guard fcntl(connection, F_SETFL, 0) == 0 else { throw socketError() }
            try lifetime.attach(connection)
            defer { lifetime.detach(connection) }
            serve(connection, stage: stage, identity: identity, token: token) {
                if lifetime.firstActivation() { onFirstActivation() }
            }
        }
        try Task.checkCancellation()
        return try lifetime.result()
    }

    private static func serve(_ descriptor: Int32, stage: NativeMiddleStage, identity: StageIPCIdentity, token: Data?,
                              onActivation: () -> Void) {
        let connection = FileHandle(fileDescriptor: descriptor, closeOnDealloc: false)
        var noSignal: Int32 = 1
        _ = setsockopt(descriptor, SOL_SOCKET, SO_NOSIGPIPE, &noSignal,
                       socklen_t(MemoryLayout<Int32>.size))
        do {
            if let token {
                var timeout = timeval(tv_sec: 3, tv_usec: 0)
                _ = setsockopt(descriptor, SOL_SOCKET, SO_RCVTIMEO, &timeout, socklen_t(MemoryLayout<timeval>.size))
                var supplied = Data()
                while supplied.count < token.count {
                    guard let part = try connection.read(upToCount: token.count - supplied.count), !part.isEmpty else { return }
                    supplied.append(part)
                }
                guard zip(token, supplied).reduce(UInt8(0), { $0 | ($1.0 ^ $1.1) }) == 0 else { return }
                timeout.tv_sec = 0
                _ = setsockopt(descriptor, SOL_SOCKET, SO_RCVTIMEO, &timeout, socklen_t(MemoryLayout<timeval>.size))
            }
            let service = MiddleStageIPC(stage: stage, context: identity.contextLimit)
            try service.serve(reading: connection, writing: connection, identity: identity, onActivation: onActivation)
        } catch {
            // Disconnects and invalid frames finish only their own connection.
        }
    }

    private static func socketError() -> NSError {
        NSError(domain: NSPOSIXErrorDomain, code: Int(errno))
    }
}
#endif
