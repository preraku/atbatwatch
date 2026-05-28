import SwiftUI

struct ContentView: View {
    @Environment(AppState.self) private var appState

    var body: some View {
        Group {
            if appState.isLoggedIn {
                DashboardView()
            } else {
                AuthView()
            }
        }
        .task { appState.refreshPushRegistration() }
    }
}
