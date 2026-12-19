import CocoonBoxKit
import Foundation
import Testing

@MainActor @Suite struct OffloadFollowerTests {
    @Test func aFollowedBoxReportsItsOffloadEventsUntilItIsDropped() async throws {
        let mock = try await MockBoxProcess()
        defer { mock.stop() }
        let box = try #require(try await mock.connection.firstBox())
        mock.connection.boxID = box.id
        var connections = 0
        var questions: [String] = []
        let follower = OffloadFollower(connect: {
            connections += 1
            return try BoxConnection(endpoint: mock.endpoint, token: "mock-token")
        }, onUpdate: { update in
            if update.entry == .question { questions.append(update.name) }
        })
        follower.follow([box.id])
        #expect(await until { mock.log().contains("events box=\(box.id)") })
        follower.follow([box.id])
        #expect(await until { await Self.ask(mock); return !questions.isEmpty })
        #expect(questions.allSatisfy { $0 == "demo" } && connections == 1)

        follower.follow([])
        try await Task.sleep(for: .milliseconds(200))
        let before = questions.count
        await Self.ask(mock)
        try await Task.sleep(for: .milliseconds(200))
        #expect(questions.count == before)
    }

    private static func ask(_ mock: MockBoxProcess) async {
        let (frames, input) = AsyncStream<Cocoonbox_Agent_V1_ExecClientFrame>.makeStream()
        input.finish()
        _ = try? await mock.connection.exec(start: .with { $0.command = "mock-question" }, input: frames) { _, _ in }
    }
}
