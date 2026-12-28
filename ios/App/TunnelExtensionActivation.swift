#if os(macOS) && WAYVEIL_DIRECT
import Foundation
import SystemExtensions

@MainActor
final class TunnelExtensionActivation: NSObject, @preconcurrency OSSystemExtensionRequestDelegate {
    private var pending: OSSystemExtensionRequest?
    private var completion: CheckedContinuation<String?, Never>?
    private var needsApproval: (() -> Void)?

    func activate(needsApproval: @escaping () -> Void) async -> String? {
        await withCheckedContinuation { continuation in
            let request = OSSystemExtensionRequest.activationRequest(
                forExtensionWithIdentifier: AppIdentity.tunnelIdentifier, queue: .main)
            pending = request
            completion = continuation
            self.needsApproval = needsApproval
            request.delegate = self
            OSSystemExtensionManager.shared.submitRequest(request)
        }
    }

    // macOS may keep an approval request pending indefinitely. Disconnect must
    // release the waiting task even if the user never opens System Settings.
    func cancel() {
        if let pending { finish(pending, message: nil) }
    }

    private func finish(_ request: OSSystemExtensionRequest, message: String?) {
        guard request === pending else { return }
        request.delegate = nil
        pending = nil
        needsApproval = nil
        completion?.resume(returning: message)
        completion = nil
    }

    func requestNeedsUserApproval(_ request: OSSystemExtensionRequest) {
        if request === pending { needsApproval?() }
    }

    func request(_ request: OSSystemExtensionRequest,
                 actionForReplacingExtension existing: OSSystemExtensionProperties,
                 withExtension candidate: OSSystemExtensionProperties) -> OSSystemExtensionRequest.ReplacementAction {
        guard request === pending else { return .cancel }
        let version = candidate.bundleShortVersion.compare(existing.bundleShortVersion, options: .numeric)
        let build = candidate.bundleVersion.compare(existing.bundleVersion, options: .numeric)
        return version == .orderedDescending || (version == .orderedSame && build != .orderedAscending) ? .replace : .cancel
    }

    func request(_ request: OSSystemExtensionRequest, didFinishWithResult result: OSSystemExtensionRequest.Result) {
        switch result {
        case .completed: finish(request, message: nil)
        case .willCompleteAfterReboot: finish(request, message: L("extension_reboot"))
        @unknown default: finish(request, message: L("start_failed"))
        }
    }

    func request(_ request: OSSystemExtensionRequest, didFailWithError error: Error) {
        let failure = error as NSError
        let misplaced = failure.domain == OSSystemExtensionErrorDomain &&
            failure.code == OSSystemExtensionError.unsupportedParentBundleLocation.rawValue
        finish(request, message: misplaced ? L("extension_location") : error.localizedDescription)
    }
}
#endif
