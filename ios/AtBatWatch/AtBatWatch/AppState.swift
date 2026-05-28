import Foundation
import Observation
import UIKit
import UserNotifications

@Observable
final class AppState {
    var isLoggedIn: Bool = APIClient.shared.token != nil
    var follows: [Player] = []
    var isLoadingFollows = false
    var followsError: String?
    var pushPermissionDenied = false
    var pendingDeviceToken: String?

    func login(email: String, password: String) async throws {
        let token = try await APIClient.shared.login(email: email, password: password)
        APIClient.shared.token = token
        isLoggedIn = true
        await loadFollows()
        if let pending = pendingDeviceToken {
            pendingDeviceToken = nil
            await handleDeviceToken(pending)
        }
        Task { await requestPushPermission() }
    }

    func signup(email: String, password: String) async throws {
        let token = try await APIClient.shared.signup(email: email, password: password)
        APIClient.shared.token = token
        isLoggedIn = true
        await loadFollows()
        if let pending = pendingDeviceToken {
            pendingDeviceToken = nil
            await handleDeviceToken(pending)
        }
        Task { await requestPushPermission() }
    }

    func logout() {
        APIClient.shared.token = nil
        isLoggedIn = false
        follows = []
        pendingDeviceToken = nil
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

    // MARK: - Push notifications

    func refreshPushRegistration() {
        guard isLoggedIn else { return }
        Task { await requestPushPermission() }
    }

    func requestPushPermission() async {
        let current = await UNUserNotificationCenter.current().notificationSettings()
        switch current.authorizationStatus {
        case .authorized, .provisional, .ephemeral:
            pushPermissionDenied = false
            await MainActor.run { UIApplication.shared.registerForRemoteNotifications() }
            return
        case .denied:
            pushPermissionDenied = true
            return
        case .notDetermined:
            break
        @unknown default:
            return
        }

        guard let granted = try? await UNUserNotificationCenter.current()
            .requestAuthorization(options: [.alert, .sound, .badge]), granted else {
            pushPermissionDenied = true
            return
        }
        pushPermissionDenied = false
        await MainActor.run { UIApplication.shared.registerForRemoteNotifications() }
    }

    func handleDeviceToken(_ hex: String) async {
        guard isLoggedIn else { pendingDeviceToken = hex; return }
        do {
            try await APIClient.shared.updateDeviceToken(hex)
            print("[APNs] device token registered with backend")
        } catch {
            // TODO: retry on transient network failure
            print("[APNs] failed to register token:", error)
        }
    }
}
