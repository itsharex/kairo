import CoreGraphics
import Foundation
import Vision

struct OCRBlockPayload: Codable {
    let text: String
    let x: Double
    let y: Double
    let w: Double
    let h: Double
    let confidence: Double
}

struct OCRPayload: Codable {
    let blocks: [OCRBlockPayload]
    let barcodes: [String]
    let codeBounds: [OCRBlockPayload]
}

enum VisionFailure: Error {
    case imageCreationFailed
    case requestFailed

    var message: String {
        switch self {
        case .imageCreationFailed:
            return "ocr: image creation failed"
        case .requestFailed:
            return "ocr: vision request failed"
        }
    }
}

private let cachedRecognitionLanguages: [String] = {
    let probe = VNRecognizeTextRequest()
    probe.recognitionLevel = .accurate
    guard let supported = try? probe.supportedRecognitionLanguages() else { return [] }
    let preferred = ["zh-Hans", "zh-Hant", "en-US"] + Locale.preferredLanguages
    var languages: [String] = []
    for language in preferred {
        if let match = supported.first(where: { language == $0 || language.hasPrefix($0 + "-") }),
           !languages.contains(match) {
            languages.append(match)
        }
    }
    return languages
}()

private let commonBarcodeSymbologies: [VNBarcodeSymbology] = [
    .qr, .ean13, .ean8, .code128, .upce, .pdf417, .aztec, .dataMatrix,
]

private let ocrWarmupOnce: Void = {
    DispatchQueue.global(qos: .utility).async {
        let w = 32, h = 32
        var pixels = [UInt8](repeating: 255, count: w * h * 4)
        guard let cgImage = pixels.withUnsafeBytes({ ptr -> CGImage? in
            guard let base = ptr.baseAddress else { return nil }
            return makeCGImage(rgba: base, width: w, height: h)
        }) else { return }
        let request = VNRecognizeTextRequest()
        request.recognitionLevel = .accurate
        request.automaticallyDetectsLanguage = true
        if !cachedRecognitionLanguages.isEmpty {
            request.recognitionLanguages = cachedRecognitionLanguages
        }
        let handler = VNImageRequestHandler(cgImage: cgImage, options: [:])
        try? handler.perform([request])
    }
}()

func warmupVisionOCR() {
    _ = ocrWarmupOnce
}

private func makeCGImage(rgba: UnsafeRawPointer, width: Int, height: Int) -> CGImage? {
    guard width > 0, height > 0 else { return nil }
    let byteCount = width * height * 4
    let data = Data(bytes: rgba, count: byteCount)
    guard let provider = CGDataProvider(data: data as CFData) else { return nil }
    // Input is an opaque top-down RGBA buffer from Go image.NRGBA.
    return CGImage(
        width: width,
        height: height,
        bitsPerComponent: 8,
        bitsPerPixel: 32,
        bytesPerRow: width * 4,
        space: CGColorSpaceCreateDeviceRGB(),
        bitmapInfo: CGBitmapInfo(rawValue: CGImageAlphaInfo.premultipliedLast.rawValue | CGBitmapInfo.byteOrder32Big.rawValue),
        provider: provider,
        decode: nil,
        shouldInterpolate: false,
        intent: .defaultIntent
    )
}

private func makeBarcodeRequest() -> VNDetectBarcodesRequest {
    let request = VNDetectBarcodesRequest()
    request.symbologies = commonBarcodeSymbologies
    return request
}

private func extractBarcodes(from request: VNDetectBarcodesRequest) -> ([String], [OCRBlockPayload]) {
    var barcodes: [String] = []
    var codeBounds: [OCRBlockPayload] = []
    if let observations = request.results {
        for observation in observations {
            if let payload = observation.payloadStringValue, !payload.isEmpty {
                barcodes.append(payload)
                let box = observation.boundingBox
                codeBounds.append(OCRBlockPayload(
                    text: payload, x: box.minX, y: box.minY,
                    w: box.width, h: box.height, confidence: Double(observation.confidence)
                ))
            }
        }
    }
    return (barcodes, codeBounds)
}

/// Runs Apple Vision offline text and barcode recognition over a top-down RGBA buffer.
/// The image data is copied into a CGImage and never leaves the process or the network.
func recognizeImage(rgba: UnsafeRawPointer, width: Int32, height: Int32, correctLanguage: Bool = true) throws -> Data {
    let w = Int(width)
    let h = Int(height)
    guard let cgImage = makeCGImage(rgba: rgba, width: w, height: h) else {
        throw VisionFailure.imageCreationFailed
    }

    let textRequest = VNRecognizeTextRequest()
    textRequest.recognitionLevel = .accurate
    textRequest.usesLanguageCorrection = correctLanguage
    // Vision otherwise defaults to English even on mixed Chinese/English screenshots.
    textRequest.automaticallyDetectsLanguage = true
    if !cachedRecognitionLanguages.isEmpty {
        textRequest.recognitionLanguages = cachedRecognitionLanguages
    }

    let barcodeRequest = makeBarcodeRequest()
    let handler = VNImageRequestHandler(cgImage: cgImage, options: [:])
    // Perform both requests together so Vision shares image decoding and pyramid
    // work; if the combined call fails, fall back to text-only so barcode issues
    // never discard recognized text.
    do {
        try handler.perform([textRequest, barcodeRequest])
    } catch {
        do {
            try handler.perform([textRequest])
        } catch {
            throw VisionFailure.requestFailed
        }
    }

    var blocks: [OCRBlockPayload] = []
    if let observations = textRequest.results {
        for observation in observations {
            guard let candidate = observation.topCandidates(1).first else { continue }
            let box = observation.boundingBox
            blocks.append(OCRBlockPayload(
                text: candidate.string,
                x: Double(box.origin.x),
                y: Double(box.origin.y),
                w: Double(box.size.width),
                h: Double(box.size.height),
                confidence: Double(candidate.confidence)
            ))
        }
    }

    let (barcodes, codeBounds) = extractBarcodes(from: barcodeRequest)

    let encoder = JSONEncoder()
    encoder.outputFormatting = [.withoutEscapingSlashes]
    return try encoder.encode(OCRPayload(blocks: blocks, barcodes: barcodes, codeBounds: codeBounds))
}

/// Runs barcode-only detection (used by QR scan and long-screenshot overview passes).
func detectBarcodesOnly(rgba: UnsafeRawPointer, width: Int32, height: Int32) throws -> Data {
    let w = Int(width)
    let h = Int(height)
    guard let cgImage = makeCGImage(rgba: rgba, width: w, height: h) else {
        throw VisionFailure.imageCreationFailed
    }
    let barcodeRequest = makeBarcodeRequest()
    let handler = VNImageRequestHandler(cgImage: cgImage, options: [:])
    do {
        try handler.perform([barcodeRequest])
    } catch {
        throw VisionFailure.requestFailed
    }
    let (barcodes, codeBounds) = extractBarcodes(from: barcodeRequest)
    let encoder = JSONEncoder()
    encoder.outputFormatting = [.withoutEscapingSlashes]
    return try encoder.encode(OCRPayload(blocks: [], barcodes: barcodes, codeBounds: codeBounds))
}
