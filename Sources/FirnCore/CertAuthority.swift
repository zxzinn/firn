import Darwin
import Foundation
import Security

public struct CATrustStatus: Sendable, Equatable {
    public var exists: Bool
    public var trusted: Bool
    public var certPath: String
    public var fingerprint: String
}

public enum CertAuthority {
    private static let openSSLPath = "/usr/bin/openssl"
    private static let securityPath = "/usr/bin/security"
    private static let pkcs12Password = "firn"
    private static let keychainLock = NSLock()
    private static var ephemeralKeychain: SecKeychain?
    private static var identityCache: [String: SecIdentity] = [:]
    private static let trustCacheLock = NSLock()
    private static var trustStatusCache: [String: (status: CATrustStatus, modTime: Date?, checkedAt: Date)] = [:]

    private static func getOrCreateEphemeralKeychain() throws -> (keychain: SecKeychain, access: SecAccess?) {
        keychainLock.lock()
        defer { keychainLock.unlock() }
        if let existing = ephemeralKeychain {
            var selfApp: SecTrustedApplication?
            var access: SecAccess?
            if SecTrustedApplicationCreateFromPath(nil, &selfApp) == errSecSuccess, let selfApp {
                _ = SecAccessCreate("FirnTLS" as CFString, [selfApp] as CFArray, &access)
            }
            return (existing, access)
        }

        // Remove stale per-process temporary keychains from previous exited runs.
        let tmpDir = FileManager.default.temporaryDirectory
        if let entries = try? FileManager.default.contentsOfDirectory(at: tmpDir, includingPropertiesForKeys: nil) {
            for item in entries where item.lastPathComponent.hasPrefix("firn-tls-") && item.lastPathComponent.hasSuffix(".keychain-db") {
                let parts = item.deletingPathExtension().lastPathComponent.split(separator: "-")
                if parts.count >= 3, let pid = Int32(parts[2]), kill(pid, 0) != 0 && errno == ESRCH {
                    try? FileManager.default.removeItem(at: item)
                }
            }
        }

        _ = SecKeychainSetUserInteractionAllowed(false)
        let kcURL = tmpDir.appendingPathComponent("firn-tls-\(getpid())-\(UUID().uuidString).keychain-db")
        try? FileManager.default.removeItem(at: kcURL)
        let pass = UUID().uuidString
        var kc: SecKeychain?
        let createStatus = SecKeychainCreate(kcURL.path, UInt32(pass.utf8.count), pass, false, nil, &kc)
        guard createStatus == errSecSuccess, let kc else {
            throw NSError(domain: "FirnCA", code: Int(createStatus), userInfo: [NSLocalizedDescriptionKey: "SecKeychainCreate failed with status \(createStatus)"])
        }
        _ = SecKeychainUnlock(kc, UInt32(pass.utf8.count), pass, true)

        var selfApp: SecTrustedApplication?
        var access: SecAccess?
        if SecTrustedApplicationCreateFromPath(nil, &selfApp) == errSecSuccess, let selfApp {
            _ = SecAccessCreate("FirnTLS" as CFString, [selfApp] as CFArray, &access)
        }
        ephemeralKeychain = kc
        return (kc, access)
    }

    private static func runTool(_ executable: String, _ args: [String]) throws -> (code: Int32, stdout: String, stderr: String) {
        let proc = Process()
        proc.executableURL = URL(fileURLWithPath: executable)
        proc.arguments = args
        let outPipe = Pipe()
        let errPipe = Pipe()
        proc.standardOutput = outPipe
        proc.standardError = errPipe
        try proc.run()
        try? outPipe.fileHandleForWriting.close()
        try? errPipe.fileHandleForWriting.close()
        defer {
            try? outPipe.fileHandleForReading.close()
            try? errPipe.fileHandleForReading.close()
        }
        var outData = Data()
        var errData = Data()
        let group = DispatchGroup()
        group.enter()
        DispatchQueue.global(qos: .userInitiated).async {
            outData = outPipe.fileHandleForReading.readDataToEndOfFile()
            group.leave()
        }
        group.enter()
        DispatchQueue.global(qos: .userInitiated).async {
            errData = errPipe.fileHandleForReading.readDataToEndOfFile()
            group.leave()
        }
        group.wait()
        proc.waitUntilExit()
        return (
            proc.terminationStatus,
            String(data: outData, encoding: .utf8) ?? "",
            String(data: errData, encoding: .utf8) ?? ""
        )
    }

    public static func sanitizeDNSLabel(_ raw: String) -> String {
        let lowered = raw.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        var out = ""
        for ch in lowered {
            if (ch >= "a" && ch <= "z") || (ch >= "0" && ch <= "9") || ch == "-" {
                out.append(ch)
            } else if ch == "_" || ch == "." || ch == " " {
                out.append("-")
            }
        }
        return out.trimmingCharacters(in: CharacterSet(charactersIn: "-"))
    }

    @discardableResult
    public static func ensureCA(in certsDir: URL = FirnPaths.certsDir) throws -> (certURL: URL, keyURL: URL) {
        let fm = FileManager.default
        try fm.createDirectory(at: certsDir, withIntermediateDirectories: true)
        let certURL = certsDir.appendingPathComponent("ca.crt")
        let keyURL = certsDir.appendingPathComponent("ca.key")
        if fm.fileExists(atPath: certURL.path) && fm.fileExists(atPath: keyURL.path) {
            return (certURL, keyURL)
        }

        let cfgURL = certsDir.appendingPathComponent(".ca-openssl.cnf")
        let cfg = """
        [req]
        distinguished_name = dn
        x509_extensions = v3_ca
        prompt = no

        [dn]
        CN = Firn Local Development CA
        O = Firn

        [v3_ca]
        basicConstraints = critical, CA:TRUE
        keyUsage = critical, keyCertSign, cRLSign
        subjectKeyIdentifier = hash
        """
        try cfg.write(to: cfgURL, atomically: true, encoding: .utf8)
        defer { try? fm.removeItem(at: cfgURL) }

        let keyGen = try runTool(openSSLPath, [
            "ecparam", "-name", "prime256v1", "-genkey", "-noout", "-out", keyURL.path
        ])
        guard keyGen.code == 0 else {
            throw NSError(domain: "FirnCA", code: 1, userInfo: [NSLocalizedDescriptionKey: "Failed generating CA key: \(keyGen.stderr)"])
        }
        chmod(keyURL.path, 0o600)

        let certGen = try runTool(openSSLPath, [
            "req", "-new", "-x509", "-sha256",
            "-key", keyURL.path,
            "-days", "3650",
            "-config", cfgURL.path,
            "-extensions", "v3_ca",
            "-out", certURL.path
        ])
        guard certGen.code == 0 else {
            throw NSError(domain: "FirnCA", code: 2, userInfo: [NSLocalizedDescriptionKey: "Failed generating CA certificate: \(certGen.stderr)"])
        }
        return (certURL, keyURL)
    }

    public static func ensureServerIdentity(
        domain: String,
        projects: [String],
        in certsDir: URL = FirnPaths.certsDir
    ) throws -> SecIdentity {
        let fm = FileManager.default
        let (caCertURL, caKeyURL) = try ensureCA(in: certsDir)
        let leafDir = certsDir.appendingPathComponent("leaves")
        try fm.createDirectory(at: leafDir, withIntermediateDirectories: true)

        let cleanDomain = domain.trimmingCharacters(in: CharacterSet(charactersIn: ".")).lowercased()
        var altNames = [
            "DNS:\(cleanDomain)",
            "DNS:*.\(cleanDomain)"
        ]
        var uniqueProjects: [String] = []
        for rawProj in Set(projects) {
            let label = sanitizeDNSLabel(rawProj)
            if !label.isEmpty {
                uniqueProjects.append(label)
            }
        }
        uniqueProjects.sort()
        for proj in uniqueProjects {
            altNames.append("DNS:*.\(proj).\(cleanDomain)")
        }

        let specKey = altNames.joined(separator: ",")
        let hashHex = specKey.utf8.reduce(UInt64(1469598103934665603)) { acc, b in
            (acc ^ UInt64(b)) &* 1099511628211
        }
        let stem = "\(cleanDomain)-\(String(hashHex, radix: 16))"
        let leafKeyURL = leafDir.appendingPathComponent("\(stem).key")
        let leafCertURL = leafDir.appendingPathComponent("\(stem).crt")
        let leafP12URL = leafDir.appendingPathComponent("\(stem).p12")

        if !fm.fileExists(atPath: leafP12URL.path) {
            let csrURL = leafDir.appendingPathComponent("\(stem).csr")
            let extURL = leafDir.appendingPathComponent("\(stem).ext")
            let srlURL = certsDir.appendingPathComponent("ca.srl")
            defer {
                try? fm.removeItem(at: csrURL)
                try? fm.removeItem(at: extURL)
            }

            let keyRes = try runTool(openSSLPath, [
                "ecparam", "-name", "prime256v1", "-genkey", "-noout", "-out", leafKeyURL.path
            ])
            guard keyRes.code == 0 else {
                throw NSError(domain: "FirnCA", code: 3, userInfo: [NSLocalizedDescriptionKey: "Failed generating leaf key: \(keyRes.stderr)"])
            }
            chmod(leafKeyURL.path, 0o600)

            let csrRes = try runTool(openSSLPath, [
                "req", "-new",
                "-key", leafKeyURL.path,
                "-subj", "/CN=*.\(cleanDomain)/O=Firn",
                "-out", csrURL.path
            ])
            guard csrRes.code == 0 else {
                throw NSError(domain: "FirnCA", code: 4, userInfo: [NSLocalizedDescriptionKey: "Failed generating leaf CSR: \(csrRes.stderr)"])
            }

            let extBody = """
            basicConstraints = CA:FALSE
            keyUsage = critical, digitalSignature, keyEncipherment
            extendedKeyUsage = serverAuth
            subjectKeyIdentifier = hash
            authorityKeyIdentifier = keyid,issuer
            subjectAltName = \(specKey)
            """
            try extBody.write(to: extURL, atomically: true, encoding: .utf8)

            let signRes = try runTool(openSSLPath, [
                "x509", "-req", "-sha256",
                "-in", csrURL.path,
                "-CA", caCertURL.path,
                "-CAkey", caKeyURL.path,
                "-CAcreateserial",
                "-CAserial", srlURL.path,
                "-days", "825",
                "-extfile", extURL.path,
                "-out", leafCertURL.path
            ])
            guard signRes.code == 0 else {
                throw NSError(domain: "FirnCA", code: 5, userInfo: [NSLocalizedDescriptionKey: "Failed signing leaf cert: \(signRes.stderr)"])
            }

            let p12Res = try runTool(openSSLPath, [
                "pkcs12", "-export",
                "-inkey", leafKeyURL.path,
                "-in", leafCertURL.path,
                "-certfile", caCertURL.path,
                "-passout", "pass:\(pkcs12Password)",
                "-out", leafP12URL.path
            ])
            guard p12Res.code == 0 else {
                throw NSError(domain: "FirnCA", code: 6, userInfo: [NSLocalizedDescriptionKey: "Failed exporting PKCS#12: \(p12Res.stderr)"])
            }
            chmod(leafP12URL.path, 0o600)
        }

        keychainLock.lock()
        if let cached = identityCache[leafP12URL.path] {
            keychainLock.unlock()
            return cached
        }
        keychainLock.unlock()

        let p12Data = try Data(contentsOf: leafP12URL)
        let (kc, access) = try getOrCreateEphemeralKeychain()
        var inputFormat = SecExternalFormat.formatPKCS12
        var itemType = SecExternalItemType.itemTypeAggregate
        var params = SecItemImportExportKeyParameters()
        params.version = UInt32(SEC_KEY_IMPORT_EXPORT_PARAMS_VERSION)
        params.passphrase = Unmanaged.passUnretained(pkcs12Password as CFString)
        params.accessRef = access.map { Unmanaged.passUnretained($0) }

        var outItems: CFArray?
        let status = SecItemImport(p12Data as CFData, nil, &inputFormat, &itemType, [], &params, kc, &outItems)
        guard status == errSecSuccess || status == errSecDuplicateItem else {
            throw NSError(domain: "FirnCA", code: Int(status), userInfo: [NSLocalizedDescriptionKey: "SecItemImport failed with status \(status)"])
        }

        var foundIdentity: SecIdentity?
        if let arr = outItems as? [Any] {
            for item in arr where CFGetTypeID(item as CFTypeRef) == SecIdentityGetTypeID() {
                foundIdentity = (item as! SecIdentity)
                break
            }
        }
        if foundIdentity == nil {
            let query: [String: Any] = [
                kSecClass as String: kSecClassIdentity,
                kSecMatchSearchList as String: [kc],
                kSecReturnRef as String: true,
                kSecMatchLimit as String: kSecMatchLimitOne,
            ]
            var ref: CFTypeRef?
            let qStatus = SecItemCopyMatching(query as CFDictionary, &ref)
            if qStatus == errSecSuccess, let ref {
                foundIdentity = (ref as! SecIdentity)
            }
        }
        guard let identity = foundIdentity else {
            throw NSError(domain: "FirnCA", code: Int(status), userInfo: [NSLocalizedDescriptionKey: "Failed extracting SecIdentity from PKCS#12"])
        }
        keychainLock.lock()
        identityCache[leafP12URL.path] = identity
        keychainLock.unlock()
        return identity
    }

    public static func caTrustStatus(in certsDir: URL = FirnPaths.certsDir) -> CATrustStatus {
        let certURL = certsDir.appendingPathComponent("ca.crt")
        let fm = FileManager.default
        let exists = fm.fileExists(atPath: certURL.path)
        guard exists else {
            trustCacheLock.lock()
            trustStatusCache.removeValue(forKey: certURL.path)
            trustCacheLock.unlock()
            return CATrustStatus(exists: false, trusted: false, certPath: certURL.path, fingerprint: "")
        }
        let modTime = (try? fm.attributesOfItem(atPath: certURL.path)[.modificationDate] as? Date)
        let now = Date()
        trustCacheLock.lock()
        if let cached = trustStatusCache[certURL.path],
           cached.modTime == modTime,
           now.timeIntervalSince(cached.checkedAt) < 60.0 {
            trustCacheLock.unlock()
            return cached.status
        }
        trustCacheLock.unlock()

        var fp = ""
        if let fpRes = try? runTool(openSSLPath, ["x509", "-in", certURL.path, "-noout", "-fingerprint", "-sha256"]),
           fpRes.code == 0 {
            fp = fpRes.stdout.trimmingCharacters(in: .whitespacesAndNewlines)
        }
        let verify = try? runTool(securityPath, ["verify-cert", "-c", certURL.path, "-L"])
        let trusted = (verify?.code == 0)
        let status = CATrustStatus(exists: true, trusted: trusted, certPath: certURL.path, fingerprint: fp)
        trustCacheLock.lock()
        trustStatusCache[certURL.path] = (status: status, modTime: modTime, checkedAt: now)
        trustCacheLock.unlock()
        return status
    }

    public static func pfAnchorContents(httpPort: UInt16, httpsPort: UInt16) -> String {
        """
        # Generated by Firn for zero-port http/https://*.firn.local access
        rdr pass on lo0 inet proto tcp from any to 127.0.0.1 port 80 -> 127.0.0.1 port \(httpPort)
        rdr pass on lo0 inet proto tcp from any to 127.0.0.1 port 443 -> 127.0.0.1 port \(httpsPort)
        rdr pass on lo0 inet6 proto tcp from any to ::1 port 80 -> ::1 port \(httpPort)
        rdr pass on lo0 inet6 proto tcp from any to ::1 port 443 -> ::1 port \(httpsPort)
        """
    }
}
