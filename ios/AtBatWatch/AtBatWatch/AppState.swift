import Foundation
import Observation

@Observable
final class AppState {
    var isLoggedIn: Bool = APIClient.shared.token != nil
    var follows: [Player] = []
    var isLoadingFollows = false
    var followsError: String?

    func login(email: String, password: String) async throws {
        let token = try await APIClient.shared.login(email: email, password: password)
        APIClient.shared.token = token
        isLoggedIn = true
        await loadFollows()
    }

    func signup(email: String, password: String) async throws {
        let token = try await APIClient.shared.signup(email: email, password: password)
        APIClient.shared.token = token
        isLoggedIn = true
        await loadFollows()
    }

    func logout() {
        APIClient.shared.token = nil
        isLoggedIn = false
        follows = []
    }

    func loadFollows() async {
        isLoadingFollows = true
        followsError = nil
        do {
            follows = try await APIClient.shared.listFollows()
        } catch {
            followsError = error.localizedDescription
        }
        isLoadingFollows = false
    }

    func addFollow(_ player: SearchPlayer) async throws {
        try await APIClient.shared.addFollow(player)
        await loadFollows()
    }

    func unfollow(playerID: Int64) async {
        do {
            try await APIClient.shared.deleteFollow(playerID: playerID)
            follows.removeAll { $0.id == playerID }
        } catch {
            followsError = error.localizedDescription
        }
    }

    func updatePrefs(playerID: Int64, notifyAtBat: Bool, notifyOnDeck: Bool) async {
        do {
            try await APIClient.shared.updatePrefs(playerID: playerID, notifyAtBat: notifyAtBat, notifyOnDeck: notifyOnDeck)
            if let i = follows.firstIndex(where: { $0.id == playerID }) {
                follows[i].notifyAtBat = notifyAtBat
                follows[i].notifyOnDeck = notifyOnDeck
            }
        } catch {
            followsError = error.localizedDescription
        }
    }
}
