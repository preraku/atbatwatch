import Foundation

struct Player: Codable, Identifiable {
    let id: Int64
    let fullName: String
    let team: String?
    let position: String?
    var notifyAtBat: Bool
    var notifyOnDeck: Bool

    enum CodingKeys: String, CodingKey {
        case id = "player_id"
        case fullName = "full_name"
        case team, position
        case notifyAtBat = "notify_at_bat"
        case notifyOnDeck = "notify_on_deck"
    }
}

struct SearchPlayer: Codable, Identifiable {
    let id: Int64
    let fullName: String
    let team: String?
    let position: String?

    enum CodingKeys: String, CodingKey {
        case id = "player_id"
        case fullName = "full_name"
        case team, position
    }
}
