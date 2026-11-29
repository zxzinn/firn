import Darwin
import Foundation
import FirnCore

public final class BalloonController {
    private let runner: any VMBackend
    private let bridge: VsockBridge
    private let minDeltaBytes: UInt64 = 256 * 1024 * 1024
    private let lock = NSLock()
    private var lastDropCachesAt: Date = .distantPast
    private var stallFloorTargetBytes: UInt64 = 0
    private var stallFloorExpiresAt: Date = .distantPast

    public init(runner: any VMBackend, bridge: VsockBridge) {
        self.runner = runner
        self.bridge = bridge
    }

    public func ensureFullCapacityForThaw() {
        runner.setBalloonTargetBytes(runner.config.maxMemoryBytes)
    }

    public func parseGuestMemorySnapshot(from vmMem: [String: Any]) -> GuestMemorySnapshot? {
        guard let total = (vmMem["totalBytes"] as? NSNumber)?.uint64Value,
              let available = (vmMem["availableBytes"] as? NSNumber)?.uint64Value else {
            return nil
        }
        let free = (vmMem["freeBytes"] as? NSNumber)?.uint64Value ?? 0
        let balloon = (vmMem["balloonInflatedBytes"] as? NSNumber)?.uint64Value ?? 0
        return GuestMemorySnapshot(
            totalBytes: total,
            freeBytes: free,
            availableBytes: available,
            balloonInflatedBytes: balloon
        )
    }

    private func clampAgainstRecentStallFloor(_ desired: UInt64, currentTarget: UInt64, snapshot: GuestMemorySnapshot) -> UInt64 {
        let now = Date()
        lock.lock()
        defer { lock.unlock() }
        if desired > currentTarget && snapshot.balloonInflatedBytes > 0 {
            stallFloorTargetBytes = max(stallFloorTargetBytes, desired)
            stallFloorExpiresAt = now.addingTimeInterval(300.0)
            return desired
        }
        if now < stallFloorExpiresAt && desired < stallFloorTargetBytes {
            return min(runner.config.maxMemoryBytes, stallFloorTargetBytes)
        }
        return desired
    }

    @discardableResult
    public func shrinkToGuestDemand(dropCaches: Bool = true, converge: Bool = true) -> [String: UInt64] {
        let hostBefore = HostProcessMetrics.current(daemonPID: getpid())
        let beforeTarget = runner.getBalloonTargetBytes()
        if dropCaches {
            let now = Date()
            lock.lock()
            let canDrop = now.timeIntervalSince(lastDropCachesAt) >= 30.0
            if canDrop {
                lastDropCachesAt = now
            }
            lock.unlock()
            if canDrop {
                _ = try? bridge.guestHTTP(method: "POST", path: "/drop-caches")
            }
        }
        guard let snap = queryGuestMemorySnapshot() else {
            let hostAfter = HostProcessMetrics.current(daemonPID: getpid())
            return [
                "beforeTargetBytes": beforeTarget,
                "afterTargetBytes": beforeTarget,
                "guestUsedBytes": runner.config.minBalloonBytes,
                "hostFootprintBeforeBytes": hostBefore.footprintBytes,
                "hostFootprintAfterBytes": hostAfter.footprintBytes,
            ]
        }
        let rawDesired = computeSafeBalloonTarget(
            snapshot: snap,
            currentTargetBytes: beforeTarget,
            minBalloonBytes: runner.config.minBalloonBytes,
            maxMemoryBytes: runner.config.maxMemoryBytes
        )
        let desired = (rawDesired > beforeTarget && snap.balloonInflatedBytes > 0)
            ? clampAgainstRecentStallFloor(rawDesired, currentTarget: beforeTarget, snapshot: snap)
            : rawDesired
        let delta = beforeTarget >= desired ? (beforeTarget - desired) : (desired - beforeTarget)
        var appliedTarget = beforeTarget
        if delta >= minDeltaBytes {
            runner.setBalloonTargetBytes(desired)
            appliedTarget = desired
        }
        if converge {
            DispatchQueue.global(qos: .utility).asyncAfter(deadline: .now() + 2.0) { [weak self] in
                guard let self, !self.runner.isHibernated, let updatedSnap = self.queryGuestMemorySnapshot() else { return }
                let curTarget = self.runner.getBalloonTargetBytes()
                var updatedDesired = computeSafeBalloonTarget(
                    snapshot: updatedSnap,
                    currentTargetBytes: curTarget,
                    minBalloonBytes: self.runner.config.minBalloonBytes,
                    maxMemoryBytes: self.runner.config.maxMemoryBytes
                )
                updatedDesired = self.clampAgainstRecentStallFloor(updatedDesired, currentTarget: curTarget, snapshot: updatedSnap)
                let gap = curTarget >= updatedDesired ? (curTarget - updatedDesired) : (updatedDesired - curTarget)
                if gap >= self.minDeltaBytes {
                    self.runner.setBalloonTargetBytes(updatedDesired)
                }
            }
        }
        let hostAfter = HostProcessMetrics.current(daemonPID: getpid())
        let used = snap.totalBytes > snap.availableBytes ? (snap.totalBytes - snap.availableBytes) : runner.config.minBalloonBytes
        return [
            "beforeTargetBytes": beforeTarget,
            "afterTargetBytes": appliedTarget,
            "guestUsedBytes": used,
            "hostFootprintBeforeBytes": hostBefore.footprintBytes,
            "hostFootprintAfterBytes": hostAfter.footprintBytes,
        ]
    }

    public func periodicIdleTrimIfHelpful() {
        if runner.isHibernated { return }
        lock.lock()
        let inStallCooldown = Date() < stallFloorExpiresAt
        lock.unlock()
        if inStallCooldown { return }

        guard let snap = queryGuestMemorySnapshot() else { return }
        let curTarget = runner.getBalloonTargetBytes()
        let desired = computeSafeBalloonTarget(
            snapshot: snap,
            currentTargetBytes: curTarget,
            minBalloonBytes: runner.config.minBalloonBytes,
            maxMemoryBytes: runner.config.maxMemoryBytes
        )
        if desired > curTarget && snap.balloonInflatedBytes > 0 {
            let backedOff = clampAgainstRecentStallFloor(desired, currentTarget: curTarget, snapshot: snap)
            runner.setBalloonTargetBytes(backedOff)
            return
        }
        if curTarget > desired &+ minDeltaBytes {
            runner.setBalloonTargetBytes(desired)
        }
    }

    @discardableResult
    public func evaluateSafetyAdjustment(from vmMem: [String: Any]) -> UInt64? {
        if runner.isHibernated { return nil }
        let currentTarget = runner.getBalloonTargetBytes()
        guard currentTarget < runner.config.maxMemoryBytes,
              let snap = parseGuestMemorySnapshot(from: vmMem) else {
            return nil
        }
        guard let next = computeSafetyExpansionTarget(
            snapshot: snap,
            currentTargetBytes: currentTarget,
            minBalloonBytes: runner.config.minBalloonBytes,
            maxMemoryBytes: runner.config.maxMemoryBytes
        ) else {
            return nil
        }
        let adjusted = clampAgainstRecentStallFloor(next, currentTarget: currentTarget, snapshot: snap)
        runner.setBalloonTargetBytes(adjusted)
        return adjusted
    }

    public func convergeAfterResume() {
        for delay in [0.35, 2.5] {
            DispatchQueue.global(qos: .utility).asyncAfter(deadline: .now() + delay) { [weak self] in
                guard let self, !self.runner.isHibernated else { return }
                self.shrinkToGuestDemand(dropCaches: false, converge: true)
            }
        }
    }

    private func queryGuestMemorySnapshot() -> GuestMemorySnapshot? {
        guard let (_, data) = try? bridge.guestHTTP(method: "GET", path: "/status", timeoutSeconds: 3.0),
              let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
              let vmMem = obj["vmMemory"] as? [String: Any] else {
            return nil
        }
        return parseGuestMemorySnapshot(from: vmMem)
    }

    public func resetBalloon() -> [String: UInt64] {
        let beforeTarget = runner.getBalloonTargetBytes()
        runner.setBalloonTargetBytes(runner.config.maxMemoryBytes)
        return [
            "beforeTargetBytes": beforeTarget,
            "afterTargetBytes": runner.config.maxMemoryBytes,
        ]
    }
}
