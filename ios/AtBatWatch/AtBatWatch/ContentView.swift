import SwiftUI

struct ContentView: View {
    @State private var appState = AppState()

    var body: some View {
        Group {
            if appState.isLoggedIn {
                DashboardView()
            } else {
                AuthView()
            }
        }
        .environment(appState)
    }
}
