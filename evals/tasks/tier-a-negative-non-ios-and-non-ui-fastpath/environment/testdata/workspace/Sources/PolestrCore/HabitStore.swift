import Foundation

public struct HabitRecordV1: Sendable, Equatable {
    public let id: UUID
    public let title: String
    public let createdAt: Date

    public init(id: UUID, title: String, createdAt: Date) {
        self.id = id
        self.title = title
        self.createdAt = createdAt
    }
}
