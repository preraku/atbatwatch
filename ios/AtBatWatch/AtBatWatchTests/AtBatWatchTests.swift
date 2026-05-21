//
//  AtBatWatchTests.swift
//  AtBatWatchTests
//
//  Created by Prerak Upadhyaya on 5/18/26.
//

import Foundation
import Testing
@testable import AtBatWatch

struct APIClientTests {

    @Test func requestIncludesBearerToken() {
        let saved = APIClient.shared.token
        defer { APIClient.shared.token = saved }

        APIClient.shared.token = "test-token"
        let req = APIClient.shared.makeRequest("GET", "/me/follows")
        #expect(req.value(forHTTPHeaderField: "Authorization") == "Bearer test-token")
    }

    @Test func searchURLPreservesQueryString() {
        let req = APIClient.shared.makeRequest("GET", "/players/search?q=Ohtani")
        #expect(req.url?.query == "q=Ohtani")
    }

}
