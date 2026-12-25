#if MESH_STAGE_NATIVE && MESH_ENROLLMENT_NATIVE
import BackgroundTasks
import Foundation
import SwiftUI

@MainActor
final class BackgroundStageJob: ObservableObject {
    static let identifierPrefix = ".stage-request."
    private static let timeLimit: TimeInterval = 120

    @Published private(set) var active = false
    @Published private(set) var status: String?
    private struct JobInput {
        let assignment: Data
        let deadline: Date
    }
    private var requestID: String?
    private var input: JobInput?
    private var cancel: (() -> Void)?

    @available(iOS 26.0, *)
    func start(_ assignment: Data) {
        guard !active, let bundle = Bundle.main.bundleIdentifier else { return }
        let id = bundle + Self.identifierPrefix + UUID().uuidString
        let deadline = Date.now.addingTimeInterval(Self.timeLimit)
        let scheduler = BGTaskScheduler.shared
        let request = BGContinuedProcessingTaskRequest(identifier: id,
                                                        title: "Mesh inference stage",
                                                        subtitle: "Serve one request within two minutes")
        request.strategy = .fail
        let registered = scheduler.register(forTaskWithIdentifier: id, using: .main) { [weak self] raw in
            guard let task = raw as? BGContinuedProcessingTask else {
                raw.setTaskCompleted(success: false)
                return
            }
            Task { @MainActor in
                guard let self else {
                    task.setTaskCompleted(success: false)
                    return
                }
                await self.run(task)
            }
        }
        guard registered else {
            status = "iOS could not register the background job."
            return
        }
        active = true
        requestID = id
        input = JobInput(assignment: assignment, deadline: deadline)
        status = "Starting the background job…"
        cancel = { [weak self] in
            scheduler.cancel(taskRequestWithIdentifier: id)
            self?.reset(status: "Background job stopped.")
        }
        do {
            try scheduler.submit(request)
        } catch {
            reset(status: error.localizedDescription)
        }
    }

    func stop() {
        cancel?()
    }

    func clearStatus() {
        if !active { status = nil }
    }

    @available(iOS 26.0, *)
    private func run(_ task: BGContinuedProcessingTask) async {
        let id = task.identifier
        guard requestID == id, let input else {
            task.setTaskCompleted(success: false)
            return
        }
        self.input = nil
        task.progress.totalUnitCount = 3
        status = "Downloading and verifying the assigned stage…"
        let work = Task.detached {
            try await StageServing.run(input.assignment, singleRequestDeadline: input.deadline, onFirstActivation: {
                Task { @MainActor in
                    guard self.requestID == id else { return }
                    task.progress.completedUnitCount = 2
                    self.status = "Processing an inference request…"
                }
            }, onReady: {
                Task { @MainActor in
                    guard self.requestID == id else { return }
                    if task.progress.completedUnitCount < 1 {
                        task.progress.completedUnitCount = 1
                        self.status = "Ready for one inference request."
                    }
                }
            })
        }
        cancel = { [weak self] in
            self?.status = "Stopping the background job…"
            work.cancel()
        }
        task.expirationHandler = { work.cancel() }
        // The native listener also enforces the absolute deadline.
        let timer = Task {
            try? await Task.sleep(for: .seconds(max(0, input.deadline.timeIntervalSinceNow)))
            if !Task.isCancelled { work.cancel() }
        }
        let succeeded: Bool
        let finalStatus: String
        do {
            succeeded = try await work.value
            if succeeded {
                finalStatus = "Background request completed."
            } else if Date.now >= input.deadline {
                finalStatus = "The background job reached its two-minute limit."
            } else {
                finalStatus = "The inference request ended before completion."
            }
        } catch {
            succeeded = false
            if Date.now >= input.deadline {
                finalStatus = "The background job reached its two-minute limit."
            } else if error is CancellationError {
                finalStatus = "Background job stopped."
            } else {
                finalStatus = error.localizedDescription
            }
        }
        timer.cancel()
        if succeeded { task.progress.completedUnitCount = task.progress.totalUnitCount }
        reset(status: finalStatus)
        task.setTaskCompleted(success: succeeded)
    }

    private func reset(status: String) {
        self.status = status
        active = false
        requestID = nil
        input = nil
        cancel = nil
    }
}
#endif
