// Verify the release using the public key shipped to users.
import CryptoKit
import Foundation

let args = CommandLine.arguments
guard args.count == 4, let key = Data(base64Encoded: args[2]),
      let signature = Data(base64Encoded: args[3]) else {
    fatalError("Expected archive path, Sparkle public key and signature")
}
let archive = try Data(contentsOf: URL(fileURLWithPath: args[1]), options: .mappedIfSafe)
let verifier = try Curve25519.Signing.PublicKey(rawRepresentation: key)
guard verifier.isValidSignature(signature, for: archive) else {
    fputs("Signature does not match the embedded Sparkle public key\n", stderr)
    exit(1)
}
