import SwiftUI

struct DashboardView: View {
    @Environment(AppState.self) private var appState
    @Environment(\.scenePhase) private var scenePhase
    @State private var showingSearch = false

    var body: some View {
        NavigationStack {
            Group {
                if appState.isLoadingFollows && appState.follows.isEmpty {
                    ProgressView()
                } else if appState.follows.isEmpty {
                    ContentUnavailableView(
                        "No players followed",
                        systemImage: "baseball",
                        description: Text("Tap + to search for players.")
                    )
                } else {
                    List(appState.follows) { player in
                        PlayerRow(player: player)
                    }
                    .refreshable { await appState.loadFollows() }
                }
            }
            .navigationTitle("Following")
            .toolbar {
                ToolbarItem(placement: .topBarLeading) {
                    Button("Log Out") { appState.logout() }
                }
                ToolbarItem(placement: .topBarTrailing) {
                    Button("Add", systemImage: "plus") { showingSearch = true }
                }
            }
            .task { await appState.loadFollows() }
            .sheet(isPresented: $showingSearch) {
                SearchView()
                    .environment(appState)
            }
            .onChange(of: scenePhase) { _, phase in
                if phase == .active { appState.refreshPushRegistration() }
            }
            .safeAreaInset(edge: .top, spacing: 0) {
                if appState.pushPermissionDenied {
                    PushPermissionBanner()
                }
            }
        }
    }
}

struct PushPermissionBanner: View {
    var body: some View {
        HStack(spacing: 12) {
            Image(systemName: "bell.slash.fill")
                .foregroundStyle(.orange)
            VStack(alignment: .leading, spacing: 2) {
                Text("Notifications disabled")
                    .font(.footnote.bold())
                Text("Enable in Settings to receive at-bat alerts.")
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }
            Spacer()
            Button("Settings") {
                if let url = URL(string: UIApplication.openSettingsURLString) {
                    UIApplication.shared.open(url)
                }
            }
            .font(.footnote.bold())
            .buttonStyle(.bordered)
        }
        .padding(.horizontal)
        .padding(.vertical, 10)
        .background(.regularMaterial)
        .overlay(alignment: .bottom) { Divider() }
    }
}

struct PlayerRow: View {
    @Environment(AppState.self) private var appState
    let player: Player

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            HStack {
                VStack(alignment: .leading, spacing: 2) {
                    Text(player.fullName).font(.body)
                    if let meta = playerMeta {
                        Text(meta).font(.caption).foregroundStyle(.secondary)
                    }
                }
                Spacer()
            }
            HStack(spacing: 12) {
                Toggle("At Bat", isOn: atBatBinding)
                Toggle("On Deck", isOn: onDeckBinding)
            }
            .toggleStyle(.button)
            .font(.caption)
        }
        .padding(.vertical, 4)
        .swipeActions(edge: .trailing) {
            Button("Unfollow", role: .destructive) {
                Task { await appState.unfollow(playerID: player.id) }
            }
        }
    }

    private var atBatBinding: Binding<Bool> {
        Binding(
            get: { player.notifyAtBat },
            set: { v in Task { await appState.updatePrefs(playerID: player.id, notifyAtBat: v, notifyOnDeck: player.notifyOnDeck) } }
        )
    }

    private var onDeckBinding: Binding<Bool> {
        Binding(
            get: { player.notifyOnDeck },
            set: { v in Task { await appState.updatePrefs(playerID: player.id, notifyAtBat: player.notifyAtBat, notifyOnDeck: v) } }
        )
    }

    private var playerMeta: String? {
        let parts = [player.position, player.team].compactMap { $0 }
        return parts.isEmpty ? nil : parts.joined(separator: " · ")
    }
}

struct SearchView: View {
    @Environment(AppState.self) private var appState
    @Environment(\.dismiss) private var dismiss
    @State private var query = ""
    @State private var results: [SearchPlayer] = []
    @State private var isSearching = false
    @State private var error: String?

    private var followedIDs: Set<Int64> { Set(appState.follows.map { $0.id }) }

    var body: some View {
        NavigationStack {
            List {
                if isSearching {
                    HStack { Spacer(); ProgressView(); Spacer() }
                } else if let error {
                    Text(error).foregroundStyle(.red)
                } else if !query.isEmpty && results.isEmpty {
                    Text("No players found.").foregroundStyle(.secondary)
                } else {
                    ForEach(results) { player in
                        SearchResultRow(player: player, isFollowed: followedIDs.contains(player.id))
                    }
                }
            }
            .navigationTitle("Add Player")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .topBarTrailing) {
                    Button("Done") { dismiss() }
                }
            }
            .searchable(text: $query, prompt: "Search MLB players")
            .task(id: query) {
                guard query.count >= 2 else { results = []; return }
                try? await Task.sleep(for: .milliseconds(350))
                guard !Task.isCancelled else { return }
                isSearching = true
                error = nil
                do {
                    results = try await APIClient.shared.searchPlayers(query: query)
                } catch {
                    self.error = error.localizedDescription
                }
                isSearching = false
            }
        }
    }
}

struct SearchResultRow: View {
    @Environment(AppState.self) private var appState
    let player: SearchPlayer
    let isFollowed: Bool
    @State private var isFollowing = false

    var body: some View {
        HStack {
            VStack(alignment: .leading, spacing: 2) {
                Text(player.fullName).font(.body)
                if let meta = playerMeta {
                    Text(meta).font(.caption).foregroundStyle(.secondary)
                }
            }
            Spacer()
            if isFollowed {
                Text("Following").font(.caption).foregroundStyle(.secondary)
            } else {
                Button(action: follow) {
                    if isFollowing {
                        ProgressView()
                    } else {
                        Text("Follow")
                    }
                }
                .buttonStyle(.borderedProminent)
                .disabled(isFollowing)
            }
        }
        .padding(.vertical, 2)
    }

    private func follow() {
        isFollowing = true
        Task {
            try? await appState.addFollow(player)
            isFollowing = false
        }
    }

    private var playerMeta: String? {
        let parts = [player.position, player.team].compactMap { $0 }
        return parts.isEmpty ? nil : parts.joined(separator: " · ")
    }
}
