import XCTest
@testable import OpenMessage

final class ContactsManagerTests: XCTestCase {
    func testAvatarPhoneKeysKeepCountryCodes() {
        XCTAssertEqual(ContactsManager.normalizedAvatarPhone("(415) 555-0105"), "+14155550105")
        XCTAssertEqual(ContactsManager.normalizedAvatarPhone("1 415 555 0105"), "+14155550105")
        XCTAssertEqual(ContactsManager.normalizedAvatarPhone("+44 415 555 0105"), "+444155550105")
    }

    func testAvatarPhoneKeysExcludeServiceAddresses() {
        XCTAssertNil(ContactsManager.normalizedAvatarPhone("32665"))
        XCTAssertNil(ContactsManager.normalizedAvatarPhone("PagerDuty14155550105"))
        XCTAssertNil(ContactsManager.normalizedAvatarPhone("14155550105@example.com"))
    }
}
