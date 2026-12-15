import Combine
import Contacts
import Foundation

@MainActor
final class ContactsManager: NSObject, ObservableObject {
    struct AvatarPayload: Codable {
        let data_url: String?
    }

    private let store = CNContactStore()
    private var phoneIndex: [String: String] = [:]
    private var nameIndex: [String: String] = [:]
    private var avatarIndex: [String: String] = [:]
    private var cacheLoaded = false
    private var accessRequestTask: Task<Bool, Never>?

    override init() {
        super.init()
        NotificationCenter.default.addObserver(
            self,
            selector: #selector(handleContactsChanged),
            name: .CNContactStoreDidChange,
            object: nil
        )
    }

    deinit {
        NotificationCenter.default.removeObserver(self)
    }

    func avatarDataURL(name: String, numbers: [String]) async -> String? {
        let phoneKeys = numbers.compactMap(Self.normalizedAvatarPhone)
        let nameKey = numbers.isEmpty ? normalizedLookupName(name) : ""
        guard !phoneKeys.isEmpty || !nameKey.isEmpty else {
            return nil
        }
        guard await ensureAccess() else {
            return nil
        }
        loadCacheIfNeeded()
        for key in phoneKeys {
            if let avatarID = phoneIndex[key], let avatar = avatarIndex[avatarID] {
                return avatar
            }
        }
        return nameIndex[nameKey].flatMap { avatarIndex[$0] }
    }

    @objc
    private func handleContactsChanged() {
        phoneIndex.removeAll()
        nameIndex.removeAll()
        avatarIndex.removeAll()
        cacheLoaded = false
    }

    private func ensureAccess() async -> Bool {
        switch CNContactStore.authorizationStatus(for: .contacts) {
        case .authorized:
            return true
        case .notDetermined:
            if let accessRequestTask {
                return await accessRequestTask.value
            }
            let task = Task<Bool, Never> {
                await Self.requestContactsAccess()
            }
            accessRequestTask = task
            let granted = await task.value
            accessRequestTask = nil
            return granted
        default:
            return false
        }
    }

    /// Wraps CNContactStore.requestAccess's completion-handler API in a
    /// nonisolated async helper. The completion block is invoked by the
    /// Contacts framework on its own background queue; keeping this helper
    /// off @MainActor prevents Swift 6's dispatch_assert_queue check from
    /// tripping when TCC prompts the user on a fresh install. The store is
    /// constructed inside the helper so no MainActor-isolated value has to
    /// cross the actor boundary.
    private nonisolated static func requestContactsAccess() async -> Bool {
        let store = CNContactStore()
        return await withCheckedContinuation { continuation in
            store.requestAccess(for: .contacts) { granted, _ in
                continuation.resume(returning: granted)
            }
        }
    }

    private func loadCacheIfNeeded() {
        guard !cacheLoaded else { return }

        let keys: [CNKeyDescriptor] = [
            CNContactIdentifierKey as CNKeyDescriptor,
            CNContactGivenNameKey as CNKeyDescriptor,
            CNContactFamilyNameKey as CNKeyDescriptor,
            CNContactMiddleNameKey as CNKeyDescriptor,
            CNContactNicknameKey as CNKeyDescriptor,
            CNContactPhoneNumbersKey as CNKeyDescriptor,
            CNContactThumbnailImageDataKey as CNKeyDescriptor,
            CNContactImageDataAvailableKey as CNKeyDescriptor,
        ]

        let request = CNContactFetchRequest(keysToFetch: keys)
        request.sortOrder = .userDefault

        var phoneLookup: [String: String] = [:]
        var sharedNumbers: Set<String> = []
        var nameLookup: [String: String] = [:]
        var avatarLookup: [String: String] = [:]

        do {
            try store.enumerateContacts(with: request) { contact, _ in
                let avatarID = contact.identifier
                for phoneNumber in contact.phoneNumbers {
                    guard let key = Self.normalizedAvatarPhone(phoneNumber.value.stringValue) else { continue }
                    if let previousID = phoneLookup.updateValue(avatarID, forKey: key), previousID != avatarID {
                        sharedNumbers.insert(key)
                    }
                }
                guard
                    contact.imageDataAvailable,
                    let data = contact.thumbnailImageData,
                    !data.isEmpty
                else {
                    return
                }

                let dataURL = avatarLookup[avatarID] ?? Self.makeDataURL(for: data)
                avatarLookup[avatarID] = dataURL

                let candidateNames = [
                    CNContactFormatter.string(from: contact, style: .fullName) ?? "",
                    contact.nickname,
                    "\(contact.givenName) \(contact.familyName)",
                ]
                for candidateName in candidateNames {
                    let normalizedName = self.normalizedLookupName(candidateName)
                    if normalizedName.isEmpty { continue }
                    nameLookup[normalizedName] = nameLookup[normalizedName] ?? avatarID
                }
            }
            for key in sharedNumbers {
                phoneLookup.removeValue(forKey: key)
            }
            phoneIndex = phoneLookup
            nameIndex = nameLookup
            avatarIndex = avatarLookup
            cacheLoaded = true
        } catch {
            phoneIndex.removeAll()
            nameIndex.removeAll()
            avatarIndex.removeAll()
            cacheLoaded = false
        }
    }

    nonisolated static func normalizedAvatarPhone(_ raw: String) -> String? {
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        let international = trimmed.hasPrefix("+")
        let number = international ? trimmed.dropFirst() : trimmed[...]
        var digits = ""
        for character in number {
            if character.isASCII && character.isNumber {
                digits.append(character)
            } else if !character.isWhitespace && !"-().".contains(character) {
                return nil
            }
        }
        guard (7...15).contains(digits.count) else { return nil }
        if international || (digits.count == 11 && digits.hasPrefix("1")) {
            return "+" + digits
        }
        if digits.count == 10 {
            return "+1" + digits
        }
        return digits
    }

    private func normalizedLookupName(_ raw: String) -> String {
        raw
            .lowercased()
            .components(separatedBy: CharacterSet.alphanumerics.inverted)
            .filter { !$0.isEmpty }
            .joined(separator: " ")
    }

    private static func makeDataURL(for data: Data) -> String {
        let mimeType = mimeType(for: data)
        return "data:\(mimeType);base64,\(data.base64EncodedString())"
    }

    private static func mimeType(for data: Data) -> String {
        if data.starts(with: [0x89, 0x50, 0x4E, 0x47]) {
            return "image/png"
        }
        if data.starts(with: [0x47, 0x49, 0x46, 0x38]) {
            return "image/gif"
        }
        return "image/jpeg"
    }
}
