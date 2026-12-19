// OffloadFollower follows the offload events of a set of boxes, each over a connection of its own; a subscription to a box's events does not keep it awake.
@MainActor
public final class OffloadFollower {
    private var tasks: [String: Task<Void, Never>] = [:]
    private let connect: @MainActor () throws -> BoxConnection
    private let onUpdate: @MainActor (Cocoonbox_Agent_V1_OffloadUpdate) -> Void

    public init(connect: @escaping @MainActor () throws -> BoxConnection, onUpdate: @escaping @MainActor (Cocoonbox_Agent_V1_OffloadUpdate) -> Void) {
        self.connect = connect
        self.onUpdate = onUpdate
    }

    // follow makes boxes the followed ones; a box that stays keeps its subscription.
    public func follow(_ boxes: Set<String>) {
        for (box, task) in tasks where !boxes.contains(box) {
            task.cancel()
            tasks[box] = nil
        }
        for box in boxes where tasks[box] == nil {
            guard let connection = try? connect() else { return }
            connection.boxID = box
            tasks[box] = Task { [onUpdate] in
                defer { connection.close() }
                await connection.followEvents(
                    onEvent: { event in
                        guard case .offload(let update) = event.body else { return }
                        await onUpdate(update)
                    },
                    onResync: {},
                    onDisconnect: { _ in }
                )
            }
        }
    }
}
