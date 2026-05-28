import Foundation

enum APIError: LocalizedError {
    case http(Int, String)
    case network(Error)

    var errorDescription: String? {
        switch self {
        case .http(_, let msg): return msg
        case .network(let e): return e.localizedDescription
        }
    }
}

final class APIClient {
    static let shared = APIClient()

    private let base = URL(string: "http://localhost:8000")!
    private let session: URLSession
    private let decoder = JSONDecoder()
    private let encoder = JSONEncoder()

    private init() {
        let config = URLSessionConfiguration.default
        config.timeoutIntervalForRequest = 15
        session = URLSession(configuration: config)
    }

    var token: String? {
        get { UserDefaults.standard.string(forKey: "auth_token") }
        set { UserDefaults.standard.set(newValue, forKey: "auth_token") }
    }

    // MARK: - Auth

    func signup(email: String, password: String) async throws -> String {
        struct Body: Encodable { let email, password: String }
        let r: TokenResponse = try await fetch("POST", "/auth/signup", body: Body(email: email, password: password))
        return r.token
    }

    func login(email: String, password: String) async throws -> String {
        struct Body: Encodable { let email, password: String }
        let r: TokenResponse = try await fetch("POST", "/auth/login", body: Body(email: email, password: password))
        return r.token
    }

    // MARK: - Follows

    func listFollows() async throws -> [Player] {
        let r: FollowsResponse = try await fetch("GET", "/me/follows")
        return r.follows
    }

    func addFollow(_ player: SearchPlayer) async throws {
        struct Body: Encodable {
            let player_id: Int64
            let full_name: String
            let team: String?
            let position: String?
        }
        let _: AddFollowResponse = try await fetch("POST", "/me/follows",
            body: Body(player_id: player.id, full_name: player.fullName, team: player.team, position: player.position))
    }

    func deleteFollow(playerID: Int64) async throws {
        try await send("DELETE", "/me/follows/\(playerID)")
    }

    func updateDeviceToken(_ hex: String) async throws {
        struct Body: Encodable { let device_token: String; let platform: String }
        try await send("PATCH", "/me/device-token", body: Body(device_token: hex, platform: "ios"))
    }

    func updatePrefs(playerID: Int64, notifyAtBat: Bool, notifyOnDeck: Bool) async throws {
        struct Body: Encodable {
            let notify_at_bat: Bool
            let notify_on_deck: Bool
        }
        try await send("PATCH", "/me/follows/\(playerID)",
            body: Body(notify_at_bat: notifyAtBat, notify_on_deck: notifyOnDeck))
    }

    // MARK: - Players

    func searchPlayers(query: String) async throws -> [SearchPlayer] {
        let q = query.addingPercentEncoding(withAllowedCharacters: .urlQueryAllowed) ?? query
        let r: SearchResponse = try await fetch("GET", "/players/search?q=\(q)")
        return r.players
    }

    // MARK: - Private helpers

    private func fetch<T: Decodable, B: Encodable>(_ method: String, _ path: String, body: B) async throws -> T {
        var req = makeRequest(method, path)
        req.httpBody = try encoder.encode(body)
        return try await execute(req)
    }

    private func fetch<T: Decodable>(_ method: String, _ path: String) async throws -> T {
        try await execute(makeRequest(method, path))
    }

    private func send<B: Encodable>(_ method: String, _ path: String, body: B) async throws {
        var req = makeRequest(method, path)
        req.httpBody = try encoder.encode(body)
        try await executeVoid(req)
    }

    private func send(_ method: String, _ path: String) async throws {
        try await executeVoid(makeRequest(method, path))
    }

    func makeRequest(_ method: String, _ path: String) -> URLRequest {
        var req = URLRequest(url: URL(string: path, relativeTo: base)!)
        req.httpMethod = method
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        if let token { req.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization") }
        return req
    }

    private func execute<T: Decodable>(_ req: URLRequest) async throws -> T {
        let (data, response) = try await session.data(for: req)
        let status = (response as? HTTPURLResponse)?.statusCode ?? 0
        guard (200..<300).contains(status) else {
            let msg = (try? decoder.decode(ErrorDetail.self, from: data))?.detail
                ?? HTTPURLResponse.localizedString(forStatusCode: status)
            throw APIError.http(status, msg)
        }
        return try decoder.decode(T.self, from: data)
    }

    private func executeVoid(_ req: URLRequest) async throws {
        let (data, response) = try await session.data(for: req)
        let status = (response as? HTTPURLResponse)?.statusCode ?? 0
        guard (200..<300).contains(status) else {
            let msg = (try? decoder.decode(ErrorDetail.self, from: data))?.detail
                ?? HTTPURLResponse.localizedString(forStatusCode: status)
            throw APIError.http(status, msg)
        }
    }
}

// MARK: - Internal response types

private struct ErrorDetail: Decodable { let detail: String }
private struct TokenResponse: Decodable { let token: String }
private struct FollowsResponse: Decodable { let follows: [Player] }
private struct SearchResponse: Decodable { let players: [SearchPlayer] }
private struct AddFollowResponse: Decodable {
    let player_id: Int64
    let full_name: String
}
