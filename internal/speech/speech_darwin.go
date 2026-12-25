//go:build darwin

package speech

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

const (
	authStatusNotDetermined int64 = 0
	authStatusAuthorized    int64 = 3

	liveZeroPeakEpsilon = 1e-6
	liveWatchdogWindow  = 1500 * time.Millisecond
	liveStopFlushWait   = 1200 * time.Millisecond
	liveLevelInterval   = 66 * time.Millisecond
)

var (
	darwinInitOnce sync.Once
	darwinReady    bool
	darwinInitErr  error

	objcAutoreleasePoolPush func() uintptr
	objcAutoreleasePoolPop  func(uintptr)

	msgSendBool       func(id objc.ID, sel objc.SEL) bool
	msgSendSetBool    func(id objc.ID, sel objc.SEL, val bool)
	msgSendInt64      func(id objc.ID, sel objc.SEL) int64
	msgSendInt64ID    func(id objc.ID, sel objc.SEL, arg objc.ID) int64
	msgSendUint32     func(id objc.ID, sel objc.SEL) uint32
	msgSendUintptr    func(id objc.ID, sel objc.SEL) uintptr
	msgSendPtr        func(id objc.ID, sel objc.SEL) unsafe.Pointer
	msgSendStartErr   func(id objc.ID, sel objc.SEL, errOut *objc.ID) bool
	msgSendInstallTap func(id objc.ID, sel objc.SEL, bus uintptr, bufferSize uint32, format objc.ID, block objc.Block)
	msgSendRemoveTap  func(id objc.ID, sel objc.SEL, bus uintptr)
	msgSendVoidID     func(id objc.ID, sel objc.SEL, arg objc.ID)

	clsNSString                           objc.Class
	clsNSMutableArray                     objc.Class
	clsNSLocale                           objc.Class
	clsNSURL                              objc.Class
	clsNSBundle                           objc.Class
	clsNSOperationQueue                   objc.Class
	clsAVCaptureDevice                    objc.Class
	clsAVAudioEngine                      objc.Class
	clsSFSpeechRecognizer                 objc.Class
	clsSFSpeechURLRecognitionRequest      objc.Class
	clsSFSpeechAudioBufferRecognitionReq  objc.Class

	selAlloc                              objc.SEL
	selInit                               objc.SEL
	selRetain                             objc.SEL
	selRelease                            objc.SEL
	selCancel                             objc.SEL
	selStop                               objc.SEL
	selReset                              objc.SEL
	selPrepare                            objc.SEL
	selStringWithUTF8String               objc.SEL
	selUTF8String                         objc.SEL
	selInitWithCapacity                   objc.SEL
	selAddObject                          objc.SEL
	selCount                              objc.SEL
	selObjectAtIndex                      objc.SEL
	selAllObjects                         objc.SEL
	selMainBundle                         objc.SEL
	selObjectForInfoDictionaryKey         objc.SEL
	selLocaleWithLocaleIdentifier         objc.SEL
	selCurrentLocale                      objc.SEL
	selLocaleIdentifier                   objc.SEL
	selLanguageCode                       objc.SEL
	selFileURLWithPath                    objc.SEL
	selLocalizedDescription               objc.SEL
	selSetMaxConcurrentOperationCount     objc.SEL
	selAuthorizationStatusForMediaType    objc.SEL
	selRequestAccessForMediaTypeHandler   objc.SEL
	selAuthorizationStatus                objc.SEL
	selRequestAuthorization               objc.SEL
	selSupportedLocales                   objc.SEL
	selInitWithLocale                     objc.SEL
	selIsAvailable                        objc.SEL
	selSupportsOnDeviceRecognition        objc.SEL
	selSetQueue                           objc.SEL
	selRecognitionTaskWithRequestHandler  objc.SEL
	selInitWithURL                        objc.SEL
	selSetShouldReportPartialResults      objc.SEL
	selSetContextualStrings               objc.SEL
	selSetRequiresOnDeviceRecognition     objc.SEL
	selAppendAudioPCMBuffer               objc.SEL
	selEndAudio                           objc.SEL
	selBestTranscription                  objc.SEL
	selFormattedString                    objc.SEL
	selIsFinal                            objc.SEL
	selInputNode                          objc.SEL
	selOutputFormatForBus                 objc.SEL
	selInstallTapOnBus                    objc.SEL
	selRemoveTapOnBus                     objc.SEL
	selStartAndReturnError                objc.SEL
	selSampleRate                         objc.SEL
	selChannelCount                       objc.SEL
	selFrameLength                        objc.SEL
	selStride                             objc.SEL
	selFormat                             objc.SEL
	selFloatChannelData                   objc.SEL
	selInt16ChannelData                   objc.SEL
	selInt32ChannelData                   objc.SEL
)

func ensureDarwinSpeech() error {
	darwinInitOnce.Do(func() {
		libObjc, err := purego.Dlopen("/usr/lib/libobjc.A.dylib", purego.RTLD_GLOBAL|purego.RTLD_NOW)
		if err != nil {
			darwinInitErr = fmt.Errorf("load libobjc: %w", err)
			return
		}
		purego.RegisterLibFunc(&objcAutoreleasePoolPush, libObjc, "objc_autoreleasePoolPush")
		purego.RegisterLibFunc(&objcAutoreleasePoolPop, libObjc, "objc_autoreleasePoolPop")

		msgSendFn, err := purego.Dlsym(libObjc, "objc_msgSend")
		if err != nil {
			darwinInitErr = fmt.Errorf("dlsym objc_msgSend: %w", err)
			return
		}
		purego.RegisterFunc(&msgSendBool, msgSendFn)
		purego.RegisterFunc(&msgSendSetBool, msgSendFn)
		purego.RegisterFunc(&msgSendInt64, msgSendFn)
		purego.RegisterFunc(&msgSendInt64ID, msgSendFn)
		purego.RegisterFunc(&msgSendUint32, msgSendFn)
		purego.RegisterFunc(&msgSendUintptr, msgSendFn)
		purego.RegisterFunc(&msgSendPtr, msgSendFn)
		purego.RegisterFunc(&msgSendStartErr, msgSendFn)
		purego.RegisterFunc(&msgSendInstallTap, msgSendFn)
		purego.RegisterFunc(&msgSendRemoveTap, msgSendFn)
		purego.RegisterFunc(&msgSendVoidID, msgSendFn)

		frameworks := []string{
			"/System/Library/Frameworks/Foundation.framework/Foundation",
			"/System/Library/Frameworks/AVFAudio.framework/AVFAudio",
			"/System/Library/Frameworks/AVFoundation.framework/AVFoundation",
			"/System/Library/Frameworks/Speech.framework/Speech",
		}
		for _, fw := range frameworks {
			if _, err := purego.Dlopen(fw, purego.RTLD_GLOBAL|purego.RTLD_LAZY); err != nil {
				darwinInitErr = fmt.Errorf("load %s: %w", fw, err)
				return
			}
		}

		clsNSString = objc.GetClass("NSString")
		clsNSMutableArray = objc.GetClass("NSMutableArray")
		clsNSLocale = objc.GetClass("NSLocale")
		clsNSURL = objc.GetClass("NSURL")
		clsNSBundle = objc.GetClass("NSBundle")
		clsNSOperationQueue = objc.GetClass("NSOperationQueue")
		clsAVCaptureDevice = objc.GetClass("AVCaptureDevice")
		clsAVAudioEngine = objc.GetClass("AVAudioEngine")
		clsSFSpeechRecognizer = objc.GetClass("SFSpeechRecognizer")
		clsSFSpeechURLRecognitionRequest = objc.GetClass("SFSpeechURLRecognitionRequest")
		clsSFSpeechAudioBufferRecognitionReq = objc.GetClass("SFSpeechAudioBufferRecognitionRequest")

		if clsSFSpeechRecognizer == 0 || clsAVAudioEngine == 0 || clsNSString == 0 {
			darwinInitErr = ErrUnavailable
			return
		}

		selAlloc = objc.RegisterName("alloc")
		selInit = objc.RegisterName("init")
		selRetain = objc.RegisterName("retain")
		selRelease = objc.RegisterName("release")
		selCancel = objc.RegisterName("cancel")
		selStop = objc.RegisterName("stop")
		selReset = objc.RegisterName("reset")
		selPrepare = objc.RegisterName("prepare")
		selStringWithUTF8String = objc.RegisterName("stringWithUTF8String:")
		selUTF8String = objc.RegisterName("UTF8String")
		selInitWithCapacity = objc.RegisterName("initWithCapacity:")
		selAddObject = objc.RegisterName("addObject:")
		selCount = objc.RegisterName("count")
		selObjectAtIndex = objc.RegisterName("objectAtIndex:")
		selAllObjects = objc.RegisterName("allObjects")
		selMainBundle = objc.RegisterName("mainBundle")
		selObjectForInfoDictionaryKey = objc.RegisterName("objectForInfoDictionaryKey:")
		selLocaleWithLocaleIdentifier = objc.RegisterName("localeWithLocaleIdentifier:")
		selCurrentLocale = objc.RegisterName("currentLocale")
		selLocaleIdentifier = objc.RegisterName("localeIdentifier")
		selLanguageCode = objc.RegisterName("languageCode")
		selFileURLWithPath = objc.RegisterName("fileURLWithPath:")
		selLocalizedDescription = objc.RegisterName("localizedDescription")
		selSetMaxConcurrentOperationCount = objc.RegisterName("setMaxConcurrentOperationCount:")
		selAuthorizationStatusForMediaType = objc.RegisterName("authorizationStatusForMediaType:")
		selRequestAccessForMediaTypeHandler = objc.RegisterName("requestAccessForMediaType:completionHandler:")
		selAuthorizationStatus = objc.RegisterName("authorizationStatus")
		selRequestAuthorization = objc.RegisterName("requestAuthorization:")
		selSupportedLocales = objc.RegisterName("supportedLocales")
		selInitWithLocale = objc.RegisterName("initWithLocale:")
		selIsAvailable = objc.RegisterName("isAvailable")
		selSupportsOnDeviceRecognition = objc.RegisterName("supportsOnDeviceRecognition")
		selSetQueue = objc.RegisterName("setQueue:")
		selRecognitionTaskWithRequestHandler = objc.RegisterName("recognitionTaskWithRequest:resultHandler:")
		selInitWithURL = objc.RegisterName("initWithURL:")
		selSetShouldReportPartialResults = objc.RegisterName("setShouldReportPartialResults:")
		selSetContextualStrings = objc.RegisterName("setContextualStrings:")
		selSetRequiresOnDeviceRecognition = objc.RegisterName("setRequiresOnDeviceRecognition:")
		selAppendAudioPCMBuffer = objc.RegisterName("appendAudioPCMBuffer:")
		selEndAudio = objc.RegisterName("endAudio")
		selBestTranscription = objc.RegisterName("bestTranscription")
		selFormattedString = objc.RegisterName("formattedString")
		selIsFinal = objc.RegisterName("isFinal")
		selInputNode = objc.RegisterName("inputNode")
		selOutputFormatForBus = objc.RegisterName("outputFormatForBus:")
		selInstallTapOnBus = objc.RegisterName("installTapOnBus:bufferSize:format:block:")
		selRemoveTapOnBus = objc.RegisterName("removeTapOnBus:")
		selStartAndReturnError = objc.RegisterName("startAndReturnError:")
		selSampleRate = objc.RegisterName("sampleRate")
		selChannelCount = objc.RegisterName("channelCount")
		selFrameLength = objc.RegisterName("frameLength")
		selStride = objc.RegisterName("stride")
		selFormat = objc.RegisterName("format")
		selFloatChannelData = objc.RegisterName("floatChannelData")
		selInt16ChannelData = objc.RegisterName("int16ChannelData")
		selInt32ChannelData = objc.RegisterName("int32ChannelData")

		darwinReady = true
	})
	return darwinInitErr
}

func withAutoreleasePool(fn func()) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pool := objcAutoreleasePoolPush()
	defer objcAutoreleasePoolPop(pool)
	fn()
}

func nsString(s string) objc.ID {
	clean := strings.ReplaceAll(s, "\x00", "")
	return objc.ID(clsNSString).Send(selStringWithUTF8String, clean)
}

func nsStringToGo(id objc.ID) string {
	if id == 0 {
		return ""
	}
	if msgSendUintptr(id, selUTF8String) == 0 {
		return ""
	}
	return objc.Send[string](id, selUTF8String)
}

func nsErrorString(errID objc.ID) string {
	if errID == 0 {
		return "unknown speech error"
	}
	desc := errID.Send(selLocalizedDescription)
	if s := strings.TrimSpace(nsStringToGo(desc)); s != "" {
		return s
	}
	return "speech framework error"
}

func hasBundleUsageDescription(key string) bool {
	if clsNSBundle == 0 {
		return false
	}
	bundle := objc.ID(clsNSBundle).Send(selMainBundle)
	if bundle == 0 {
		return false
	}
	return bundle.Send(selObjectForInfoDictionaryKey, nsString(key)) != 0
}

func speechAuthStatusRaw() int64 {
	if err := ensureDarwinSpeech(); err != nil {
		return -1
	}
	var st int64
	withAutoreleasePool(func() {
		st = msgSendInt64(objc.ID(clsSFSpeechRecognizer), selAuthorizationStatus)
	})
	return st
}

// ProbeStatus probes Apple Speech framework availability without triggering any macOS TCC prompt.
func ProbeStatus() Status {
	if err := ensureDarwinSpeech(); err != nil || !darwinReady {
		return Status{
			Available:                 false,
			SupportsContextualStrings: false,
			Platform:                  "darwin",
		}
	}
	return Status{
		Available:                 true,
		Engine:                    EngineAppleNative,
		SupportsContextualStrings: true,
		Platform:                  "darwin",
	}
}

func ensureSpeechAuthorization(ctx context.Context, allowPrompt bool) error {
	var status int64
	var hasKey bool
	withAutoreleasePool(func() {
		status = msgSendInt64(objc.ID(clsSFSpeechRecognizer), selAuthorizationStatus)
		if status == authStatusNotDetermined {
			hasKey = hasBundleUsageDescription("NSSpeechRecognitionUsageDescription")
		}
	})
	switch status {
	case authStatusAuthorized:
		return nil
	case authStatusNotDetermined:
		if !allowPrompt || !hasKey {
			return fmt.Errorf("%w: speech recognition permission not determined and prompt unavailable in current process", ErrNotAllowed)
		}
		ch := make(chan int64, 1)
		var once sync.Once
		block := objc.NewBlock(func(_ objc.Block, st int64) {
			once.Do(func() {
				ch <- st
			})
		})
		withAutoreleasePool(func() {
			objc.ID(clsSFSpeechRecognizer).Send(selRequestAuthorization, block)
		})
		defer block.Release()
		select {
		case next := <-ch:
			if next == authStatusAuthorized {
				return nil
			}
			return fmt.Errorf("%w: speech recognition permission denied", ErrNotAllowed)
		case <-ctx.Done():
			return ctx.Err()
		}
	default:
		return fmt.Errorf("%w: speech recognition permission denied or restricted", ErrNotAllowed)
	}
}

func ensureMicrophoneAuthorization(ctx context.Context, allowPrompt bool) error {
	var status int64
	var hasKey bool
	withAutoreleasePool(func() {
		mediaAudio := nsString("soun")
		status = msgSendInt64ID(objc.ID(clsAVCaptureDevice), selAuthorizationStatusForMediaType, mediaAudio)
		if status == authStatusNotDetermined {
			hasKey = hasBundleUsageDescription("NSMicrophoneUsageDescription")
		}
	})
	switch status {
	case authStatusAuthorized:
		return nil
	case authStatusNotDetermined:
		if !allowPrompt || !hasKey {
			return fmt.Errorf("%w: microphone permission not determined and prompt unavailable in current process", ErrNotAllowed)
		}
		ch := make(chan bool, 1)
		var once sync.Once
		block := objc.NewBlock(func(_ objc.Block, granted bool) {
			once.Do(func() {
				ch <- granted
			})
		})
		withAutoreleasePool(func() {
			mediaAudio := nsString("soun")
			objc.ID(clsAVCaptureDevice).Send(selRequestAccessForMediaTypeHandler, mediaAudio, block)
		})
		defer block.Release()
		select {
		case granted := <-ch:
			if granted {
				return nil
			}
			return fmt.Errorf("%w: microphone permission denied", ErrNotAllowed)
		case <-ctx.Done():
			return ctx.Err()
		}
	default:
		return fmt.Errorf("%w: microphone permission denied or restricted", ErrNotAllowed)
	}
}

func normalizeLocaleKey(s string) string {
	return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(s), "_", "-"))
}

func localePrimaryLanguage(s string) string {
	key := normalizeLocaleKey(s)
	if idx := strings.IndexByte(key, '-'); idx > 0 {
		return key[:idx]
	}
	return key
}

// resolveSpeechLocale returns a retained NSLocale matching requested locale (exact or language-code fallback).
// Caller must release the returned objc.ID when non-zero.
func resolveSpeechLocale(requested string) objc.ID {
	normReq := NormalizeLocaleTag(requested)
	reqKey := normalizeLocaleKey(normReq)
	reqLang := localePrimaryLanguage(normReq)

	var resolved objc.ID
	withAutoreleasePool(func() {
		supportedSet := objc.ID(clsSFSpeechRecognizer).Send(selSupportedLocales)
		if supportedSet != 0 {
			all := supportedSet.Send(selAllObjects)
			if all != 0 {
				count := msgSendUintptr(all, selCount)
				var langMatch objc.ID
				for i := uintptr(0); i < count; i++ {
					loc := all.Send(selObjectAtIndex, i)
					if loc == 0 {
						continue
					}
					ident := normalizeLocaleKey(nsStringToGo(loc.Send(selLocaleIdentifier)))
					if ident == reqKey {
						resolved = loc.Send(selRetain)
						return
					}
					if langMatch == 0 {
						lang := strings.ToLower(strings.TrimSpace(nsStringToGo(loc.Send(selLanguageCode))))
						if lang == reqLang || localePrimaryLanguage(ident) == reqLang {
							langMatch = loc
						}
					}
				}
				if langMatch != 0 {
					resolved = langMatch.Send(selRetain)
					return
				}
			}
		}
		if loc := objc.ID(clsNSLocale).Send(selLocaleWithLocaleIdentifier, nsString(normReq)); loc != 0 {
			resolved = loc.Send(selRetain)
			return
		}
		if cur := objc.ID(clsNSLocale).Send(selCurrentLocale); cur != 0 {
			resolved = cur.Send(selRetain)
		}
	})
	return resolved
}

func applyContextualStrings(req objc.ID, terms []string) {
	clean := SanitizeContextualStrings(terms)
	if len(clean) == 0 || req == 0 {
		return
	}
	arr := objc.ID(clsNSMutableArray).Send(selAlloc).Send(selInitWithCapacity, uintptr(len(clean)))
	if arr == 0 {
		return
	}
	defer arr.Send(selRelease)
	for _, term := range clean {
		if ns := nsString(term); ns != 0 {
			arr.Send(selAddObject, ns)
		}
	}
	req.Send(selSetContextualStrings, arr)
}

func newRecognizerAndQueue(localeStr string) (recognizer objc.ID, queue objc.ID, err error) {
	loc := resolveSpeechLocale(localeStr)
	if loc == 0 {
		return 0, 0, fmt.Errorf("%w: could not resolve speech locale %q", ErrUnavailable, localeStr)
	}
	defer loc.Send(selRelease)

	withAutoreleasePool(func() {
		recognizer = objc.ID(clsSFSpeechRecognizer).Send(selAlloc).Send(selInitWithLocale, loc)
		if recognizer == 0 {
			return
		}
		queue = objc.ID(clsNSOperationQueue).Send(selAlloc).Send(selInit)
		if queue != 0 {
			queue.Send(selSetMaxConcurrentOperationCount, int64(1))
			recognizer.Send(selSetQueue, queue)
		}
	})
	if recognizer == 0 {
		if queue != 0 {
			queue.Send(selRelease)
		}
		return 0, 0, fmt.Errorf("%w: speech recognizer unavailable for locale %q", ErrUnavailable, localeStr)
	}
	return recognizer, queue, nil
}

// TranscribeWAVBytes writes wavBytes to a private 0600 temporary .wav file and transcribes it natively.
func TranscribeWAVBytes(ctx context.Context, wavBytes []byte, opts TranscribeOptions) (string, error) {
	if len(wavBytes) == 0 {
		return "", ErrInvalidAudio
	}
	tmp, err := os.CreateTemp("", "h8o-speech-*.wav")
	if err != nil {
		return "", fmt.Errorf("create temp wav: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	if err := os.Chmod(tmpPath, 0o600); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("chmod temp wav: %w", err)
	}
	if _, err := tmp.Write(wavBytes); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("write temp wav: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close temp wav: %w", err)
	}
	return TranscribeFile(ctx, tmpPath, opts)
}

// TranscribeFile transcribes an audio file using macOS Apple Speech framework via purego/objc.
func TranscribeFile(ctx context.Context, audioPath string, opts TranscribeOptions) (string, error) {
	if strings.TrimSpace(audioPath) == "" {
		return "", ErrInvalidAudio
	}
	if _, err := os.Stat(audioPath); err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidAudio, err)
	}
	if err := ensureDarwinSpeech(); err != nil {
		return "", err
	}
	if err := ensureSpeechAuthorization(ctx, opts.AllowAuthPrompt); err != nil {
		return "", err
	}

	recognizer, queue, err := newRecognizerAndQueue(opts.Locale)
	if err != nil {
		return "", err
	}
	defer func() {
		withAutoreleasePool(func() {
			if recognizer != 0 {
				recognizer.Send(selRelease)
			}
			if queue != 0 {
				queue.Send(selRelease)
			}
		})
	}()

	var available, supportsOnDevice bool
	withAutoreleasePool(func() {
		available = objc.Send[bool](recognizer, selIsAvailable)
		supportsOnDevice = objc.Send[bool](recognizer, selSupportsOnDeviceRecognition)
	})
	if !available {
		return "", fmt.Errorf("%w: speech recognizer currently unavailable", ErrUnavailable)
	}

	runOnce := func(requireOnDevice bool) (string, error) {
		type outcome struct {
			text string
			err  error
		}
		resCh := make(chan outcome, 1)
		var (
			once     sync.Once
			lastText string
			textMu   sync.Mutex
		)
		finish := func(text string, err error) {
			once.Do(func() {
				resCh <- outcome{text: strings.TrimSpace(text), err: err}
			})
		}

		block := objc.NewBlock(func(_ objc.Block, result objc.ID, errObj objc.ID) {
			withAutoreleasePool(func() {
				if result != 0 {
					tr := result.Send(selBestTranscription)
					if tr != 0 {
						txt := strings.TrimSpace(nsStringToGo(tr.Send(selFormattedString)))
						if txt != "" {
							textMu.Lock()
							lastText = txt
							textMu.Unlock()
						}
					}
					if msgSendBool(result, selIsFinal) {
						textMu.Lock()
						finalTxt := lastText
						textMu.Unlock()
						finish(finalTxt, nil)
						return
					}
				}
				if errObj != 0 {
					textMu.Lock()
					partial := lastText
					textMu.Unlock()
					finish(partial, errors.New(nsErrorString(errObj)))
				}
			})
		})

		var req, task objc.ID
		withAutoreleasePool(func() {
			fileURL := objc.ID(clsNSURL).Send(selFileURLWithPath, nsString(audioPath))
			req = objc.ID(clsSFSpeechURLRecognitionRequest).Send(selAlloc).Send(selInitWithURL, fileURL)
			if req == 0 {
				return
			}
			msgSendSetBool(req, selSetShouldReportPartialResults, false)
			applyContextualStrings(req, opts.ContextualStrings)
			if supportsOnDevice {
				msgSendSetBool(req, selSetRequiresOnDeviceRecognition, requireOnDevice)
			}
			task = recognizer.Send(selRecognitionTaskWithRequestHandler, req, block)
			if task != 0 {
				task.Send(selRetain)
			}
		})

		defer func() {
			withAutoreleasePool(func() {
				if task != 0 {
					task.Send(selCancel)
					task.Send(selRelease)
				}
				if req != 0 {
					req.Send(selRelease)
				}
			})
			block.Release()
		}()

		if req == 0 || task == 0 {
			return "", fmt.Errorf("%w: failed to start speech recognition task", ErrUnavailable)
		}

		select {
		case out := <-resCh:
			return out.text, out.err
		case <-ctx.Done():
			withAutoreleasePool(func() {
				task.Send(selCancel)
			})
			return "", ctx.Err()
		}
	}

	if supportsOnDevice {
		text, err := runOnce(true)
		if err == nil {
			return text, nil
		}
		if strings.TrimSpace(text) != "" || ctx.Err() != nil {
			return text, err
		}
		// On-device recognition failed without producing text; retry once allowing server fallback.
		return runOnce(false)
	}
	return runOnce(false)
}

func measurePCMBuffer(buf objc.ID) (peak float64, rms float64, frames uint32) {
	frames = msgSendUint32(buf, selFrameLength)
	if frames == 0 {
		return 0, 0, 0
	}
	formatID := buf.Send(selFormat)
	channels := uint32(1)
	if formatID != 0 {
		if ch := msgSendUint32(formatID, selChannelCount); ch > 0 {
			channels = ch
		}
	}
	stride := msgSendUintptr(buf, selStride)
	if stride == 0 {
		stride = 1
	}
	sliceLen := (int(frames)-1)*int(stride) + 1
	if sliceLen <= 0 {
		return 0, 0, frames
	}

	var sumSq float64
	totalSamples := float64(frames) * float64(channels)

	if floatTable := msgSendPtr(buf, selFloatChannelData); floatTable != nil {
		chPtrs := unsafe.Slice((*unsafe.Pointer)(floatTable), channels)
		for _, chPtr := range chPtrs {
			if chPtr == nil {
				continue
			}
			samples := unsafe.Slice((*float32)(chPtr), sliceLen)
			for i := 0; i < int(frames); i++ {
				v := float64(samples[i*int(stride)])
				av := math.Abs(v)
				if av > peak {
					peak = av
				}
				sumSq += v * v
			}
		}
		return peak, math.Sqrt(sumSq / totalSamples), frames
	}

	if i16Table := msgSendPtr(buf, selInt16ChannelData); i16Table != nil {
		const inv16 = 1.0 / 32768.0
		chPtrs := unsafe.Slice((*unsafe.Pointer)(i16Table), channels)
		for _, chPtr := range chPtrs {
			if chPtr == nil {
				continue
			}
			samples := unsafe.Slice((*int16)(chPtr), sliceLen)
			for i := 0; i < int(frames); i++ {
				v := float64(samples[i*int(stride)]) * inv16
				av := math.Abs(v)
				if av > peak {
					peak = av
				}
				sumSq += v * v
			}
		}
		return peak, math.Sqrt(sumSq / totalSamples), frames
	}

	if i32Table := msgSendPtr(buf, selInt32ChannelData); i32Table != nil {
		const inv32 = 1.0 / 2147483648.0
		chPtrs := unsafe.Slice((*unsafe.Pointer)(i32Table), channels)
		for _, chPtr := range chPtrs {
			if chPtr == nil {
				continue
			}
			samples := unsafe.Slice((*int32)(chPtr), sliceLen)
			for i := 0; i < int(frames); i++ {
				v := float64(samples[i*int(stride)]) * inv32
				av := math.Abs(v)
				if av > peak {
					peak = av
				}
				sumSq += v * v
			}
		}
		return peak, math.Sqrt(sumSq / totalSamples), frames
	}

	return 0, 0, frames
}

func rmsToNormalizedLevel(rms float64) float64 {
	if rms <= 1e-5 {
		return 0
	}
	db := 20.0 * math.Log10(rms)
	norm := (db + 56.0) / 46.0
	if norm < 0 {
		return 0
	}
	if norm > 1 {
		return 1
	}
	return norm
}

type darwinLiveSession struct {
	ctx               context.Context
	contextualStrings []string
	onEvent           func(StreamEvent)

	opMu         sync.Mutex
	engine       objc.ID
	recognizer   objc.ID
	queue        objc.ID
	tapInstalled bool
	tapBlock     objc.Block

	reqMu       sync.RWMutex
	currentReq  objc.ID
	currentTask objc.ID
	resultBlock objc.Block
	taskGen     uint64

	tapActive      atomic.Bool
	frameCount     atomic.Uint64
	maxPeakBits    atomic.Uint64
	lastLevelNs    atomic.Int64
	smoothedLvlBit atomic.Uint64

	textMu         sync.Mutex
	committedText  string
	currentSegText string
	stopping       bool
	cancelled      bool

	stopSig      chan struct{}
	cancelSig    chan struct{}
	cancelCh     chan struct{}
	finalCh      chan struct{}
	watchdogStop chan struct{}
	done         chan struct{}

	stopOnce         sync.Once
	cancelOnce       sync.Once
	watchdogStopOnce sync.Once
	teardownOnce     sync.Once
}

// StartLiveStream starts a pure-Go macOS AVAudioEngine + SFSpeechRecognizer streaming session.
func StartLiveStream(ctx context.Context, opts StreamOptions, onEvent func(StreamEvent)) (LiveSession, error) {
	if err := ensureDarwinSpeech(); err != nil {
		return nil, err
	}
	if err := ensureMicrophoneAuthorization(ctx, opts.AllowAuthPrompt); err != nil {
		return nil, err
	}
	if err := ensureSpeechAuthorization(ctx, opts.AllowAuthPrompt); err != nil {
		return nil, err
	}

	recognizer, queue, err := newRecognizerAndQueue(opts.Locale)
	if err != nil {
		return nil, err
	}
	var available bool
	withAutoreleasePool(func() {
		available = objc.Send[bool](recognizer, selIsAvailable)
	})
	if !available {
		withAutoreleasePool(func() {
			recognizer.Send(selRelease)
			if queue != 0 {
				queue.Send(selRelease)
			}
		})
		return nil, fmt.Errorf("%w: speech recognizer currently unavailable", ErrUnavailable)
	}

	var engine objc.ID
	withAutoreleasePool(func() {
		engine = objc.ID(clsAVAudioEngine).Send(selAlloc).Send(selInit)
	})
	if engine == 0 {
		withAutoreleasePool(func() {
			recognizer.Send(selRelease)
			if queue != 0 {
				queue.Send(selRelease)
			}
		})
		return nil, fmt.Errorf("%w: failed to initialize AVAudioEngine", ErrAudioCapture)
	}

	s := &darwinLiveSession{
		ctx:               ctx,
		contextualStrings: SanitizeContextualStrings(opts.ContextualStrings),
		onEvent:           onEvent,
		engine:            engine,
		recognizer:        recognizer,
		queue:             queue,
		stopSig:           make(chan struct{}, 1),
		cancelSig:         make(chan struct{}, 1),
		cancelCh:          make(chan struct{}),
		finalCh:           make(chan struct{}, 4),
		watchdogStop:      make(chan struct{}),
		done:              make(chan struct{}),
	}

	if err := s.startInitialLocked(); err != nil {
		s.teardownResources()
		return nil, err
	}

	// Emit listening ONLY after permissions passed and engine.startAndReturnError: succeeded.
	if s.onEvent != nil {
		s.onEvent(StreamEvent{Type: "listening", Engine: EngineAppleNative})
	}

	go s.runWatchdog()
	go s.runLifecycle()
	return s, nil
}

func (s *darwinLiveSession) Stop() {
	s.stopOnce.Do(func() {
		select {
		case s.stopSig <- struct{}{}:
		default:
		}
	})
}

func (s *darwinLiveSession) Cancel() {
	s.cancelOnce.Do(func() {
		close(s.cancelCh)
		select {
		case s.cancelSig <- struct{}{}:
		default:
		}
	})
}

func (s *darwinLiveSession) Done() <-chan struct{} {
	return s.done
}

func (s *darwinLiveSession) stopWatchdog() {
	s.watchdogStopOnce.Do(func() {
		close(s.watchdogStop)
	})
}

func (s *darwinLiveSession) recordPeak(peak float64) {
	for {
		curBits := s.maxPeakBits.Load()
		cur := math.Float64frombits(curBits)
		if peak <= cur {
			return
		}
		if s.maxPeakBits.CompareAndSwap(curBits, math.Float64bits(peak)) {
			return
		}
	}
}

func (s *darwinLiveSession) handleAudioTap(pcmBuf objc.ID) {
	if !s.tapActive.Load() || pcmBuf == 0 {
		return
	}
	withAutoreleasePool(func() {
		peak, rms, frames := measurePCMBuffer(pcmBuf)
		if frames > 0 {
			s.frameCount.Add(uint64(frames))
			s.recordPeak(peak)
			rawLevel := rmsToNormalizedLevel(rms)
			prevLvl := math.Float64frombits(s.smoothedLvlBit.Load())
			alpha := 0.25
			if rawLevel > prevLvl {
				alpha = 0.5
			}
			nextLvl := prevLvl + (rawLevel-prevLvl)*alpha
			s.smoothedLvlBit.Store(math.Float64bits(nextLvl))

			nowNs := time.Now().UnixNano()
			prevNs := s.lastLevelNs.Load()
			if nowNs-prevNs >= liveLevelInterval.Nanoseconds() && s.lastLevelNs.CompareAndSwap(prevNs, nowNs) {
				if s.onEvent != nil {
					s.onEvent(StreamEvent{Type: "level", RMS: math.Round(nextLvl*1000) / 1000})
				}
			}
		}

		s.reqMu.RLock()
		req := s.currentReq
		if req != 0 && s.tapActive.Load() {
			msgSendVoidID(req, selAppendAudioPCMBuffer, pcmBuf)
		}
		s.reqMu.RUnlock()
	})
}

func (s *darwinLiveSession) installTapAndStartEngineLocked() error {
	var startErr error
	withAutoreleasePool(func() {
		inputNode := s.engine.Send(selInputNode)
		if inputNode == 0 {
			startErr = fmt.Errorf("%w: audio input node unavailable", ErrAudioCapture)
			return
		}
		format := inputNode.Send(selOutputFormatForBus, uintptr(0))
		if format == 0 {
			startErr = fmt.Errorf("%w: audio input format unavailable", ErrAudioCapture)
			return
		}
		sampleRate := objc.Send[float64](format, selSampleRate)
		chCount := msgSendUint32(format, selChannelCount)
		if sampleRate <= 0 || chCount == 0 {
			startErr = fmt.Errorf("%w: invalid audio input format (sampleRate=%.1f channels=%d)", ErrAudioCapture, sampleRate, chCount)
			return
		}

		tapBlock := objc.NewBlock(func(_ objc.Block, pcmBuf objc.ID, _ objc.ID) {
			s.handleAudioTap(pcmBuf)
		})
		s.tapBlock = tapBlock
		s.tapActive.Store(true)
		msgSendInstallTap(inputNode, selInstallTapOnBus, uintptr(0), uint32(1024), format, tapBlock)
		s.tapInstalled = true

		s.engine.Send(selPrepare)
		var nsErr objc.ID
		if !msgSendStartErr(s.engine, selStartAndReturnError, &nsErr) {
			s.tapActive.Store(false)
			msgSendRemoveTap(inputNode, selRemoveTapOnBus, uintptr(0))
			s.tapInstalled = false
			s.tapBlock.Release()
			s.tapBlock = 0
			startErr = fmt.Errorf("%w: %s", ErrAudioCapture, nsErrorString(nsErr))
		}
	})
	return startErr
}

func (s *darwinLiveSession) startRecognitionTaskLocked() error {
	var oldTask, oldReq objc.ID
	var oldBlock objc.Block

	s.reqMu.Lock()
	s.taskGen++
	gen := s.taskGen
	oldTask = s.currentTask
	oldReq = s.currentReq
	oldBlock = s.resultBlock
	s.currentTask = 0
	s.currentReq = 0
	s.resultBlock = 0
	s.reqMu.Unlock()

	withAutoreleasePool(func() {
		if oldReq != 0 {
			oldReq.Send(selEndAudio)
		}
		if oldTask != 0 {
			oldTask.Send(selCancel)
			oldTask.Send(selRelease)
		}
		if oldReq != 0 {
			oldReq.Send(selRelease)
		}
	})
	if oldBlock != 0 {
		oldBlock.Release()
	}

	resultBlock := objc.NewBlock(func(_ objc.Block, result objc.ID, errObj objc.ID) {
		withAutoreleasePool(func() {
			s.handleRecognitionCallback(gen, result, errObj)
		})
	})

	var req, task objc.ID
	withAutoreleasePool(func() {
		req = objc.ID(clsSFSpeechAudioBufferRecognitionReq).Send(selAlloc).Send(selInit)
		if req == 0 {
			return
		}
		msgSendSetBool(req, selSetShouldReportPartialResults, true)
		applyContextualStrings(req, s.contextualStrings)
		task = s.recognizer.Send(selRecognitionTaskWithRequestHandler, req, resultBlock)
		if task != 0 {
			task.Send(selRetain)
		}
	})
	if req == 0 || task == 0 {
		withAutoreleasePool(func() {
			if task != 0 {
				task.Send(selCancel)
				task.Send(selRelease)
			}
			if req != 0 {
				req.Send(selRelease)
			}
		})
		resultBlock.Release()
		return fmt.Errorf("%w: failed to start live speech recognition task", ErrUnavailable)
	}

	s.reqMu.Lock()
	s.currentReq = req
	s.currentTask = task
	s.resultBlock = resultBlock
	s.reqMu.Unlock()
	return nil
}

func (s *darwinLiveSession) startInitialLocked() error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if err := s.startRecognitionTaskLocked(); err != nil {
		return err
	}
	return s.installTapAndStartEngineLocked()
}

func (s *darwinLiveSession) handleRecognitionCallback(gen uint64, result objc.ID, errObj objc.ID) {
	s.reqMu.RLock()
	activeGen := s.taskGen
	s.reqMu.RUnlock()
	if gen != activeGen {
		return
	}

	if result != 0 {
		var segText string
		if tr := result.Send(selBestTranscription); tr != 0 {
			segText = strings.TrimSpace(nsStringToGo(tr.Send(selFormattedString)))
		}
		isFinal := msgSendBool(result, selIsFinal)

		s.textMu.Lock()
		if s.cancelled {
			s.textMu.Unlock()
			return
		}
		stopping := s.stopping
		combined := JoinTranscript(s.committedText, segText)
		if isFinal {
			s.committedText = combined
			s.currentSegText = ""
		} else {
			s.currentSegText = segText
		}
		s.textMu.Unlock()

		if combined != "" && s.onEvent != nil {
			s.onEvent(StreamEvent{
				Type:    "transcript",
				Text:    combined,
				IsFinal: isFinal,
			})
		}

		if isFinal {
			if stopping {
				select {
				case s.finalCh <- struct{}{}:
				default:
				}
			} else {
				go s.rolloverRecognitionTask(gen)
			}
			return
		}
	}

	if errObj != 0 {
		s.textMu.Lock()
		cancelled := s.cancelled
		stopping := s.stopping
		partial := strings.TrimSpace(s.currentSegText)
		committed := s.committedText
		if !cancelled && !stopping && partial != "" {
			combined := JoinTranscript(committed, partial)
			s.committedText = combined
			s.currentSegText = ""
			s.textMu.Unlock()
			if s.onEvent != nil {
				s.onEvent(StreamEvent{Type: "transcript", Text: combined, IsFinal: true})
			}
			go s.rolloverRecognitionTask(gen)
			return
		}
		s.textMu.Unlock()

		if cancelled {
			return
		}
		if stopping {
			select {
			case s.finalCh <- struct{}{}:
			default:
			}
			return
		}
		// Roll over silently on empty-segment task timeout or transient cancellation if engine is still running.
		if s.tapActive.Load() {
			go s.rolloverRecognitionTask(gen)
		}
	}
}

func (s *darwinLiveSession) rolloverRecognitionTask(expectedGen uint64) {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.textMu.Lock()
	inactive := s.stopping || s.cancelled
	s.textMu.Unlock()
	if inactive {
		return
	}
	s.reqMu.RLock()
	curGen := s.taskGen
	s.reqMu.RUnlock()
	if curGen != expectedGen {
		return
	}
	if err := s.startRecognitionTaskLocked(); err != nil {
		if s.onEvent != nil {
			s.onEvent(StreamEvent{
				Type:    "error",
				Code:    ErrorCode(err),
				Message: err.Error(),
			})
		}
		s.Cancel()
	}
}

func (s *darwinLiveSession) resetEngineOnce() error {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.textMu.Lock()
	inactive := s.stopping || s.cancelled
	s.textMu.Unlock()
	if inactive {
		return nil
	}

	s.tapActive.Store(false)
	withAutoreleasePool(func() {
		if s.engine != 0 {
			if s.tapInstalled {
				if inputNode := s.engine.Send(selInputNode); inputNode != 0 {
					msgSendRemoveTap(inputNode, selRemoveTapOnBus, uintptr(0))
				}
				s.tapInstalled = false
			}
			s.engine.Send(selStop)
			s.engine.Send(selReset)
		}
	})
	if s.tapBlock != 0 {
		s.tapBlock.Release()
		s.tapBlock = 0
	}

	s.frameCount.Store(0)
	s.maxPeakBits.Store(0)
	return s.installTapAndStartEngineLocked()
}

func (s *darwinLiveSession) hasHealthyAudio() bool {
	return s.frameCount.Load() > 0 && math.Float64frombits(s.maxPeakBits.Load()) >= liveZeroPeakEpsilon
}

func (s *darwinLiveSession) runWatchdog() {
	timer := time.NewTimer(liveWatchdogWindow)
	defer timer.Stop()

	select {
	case <-s.watchdogStop:
		return
	case <-s.cancelCh:
		return
	case <-timer.C:
	}

	if s.hasHealthyAudio() {
		return
	}

	if err := s.resetEngineOnce(); err != nil {
		if s.onEvent != nil {
			s.onEvent(StreamEvent{
				Type:    "error",
				Code:    "audio-capture",
				Message: err.Error(),
			})
		}
		s.Cancel()
		return
	}

	s.textMu.Lock()
	inactive := s.stopping || s.cancelled
	s.textMu.Unlock()
	if inactive {
		return
	}

	if s.onEvent != nil {
		s.onEvent(StreamEvent{
			Type:   "fallback",
			Engine: EngineAppleNative,
			Reason: "zero_frames_reset",
		})
	}

	timer2 := time.NewTimer(liveWatchdogWindow)
	defer timer2.Stop()
	select {
	case <-s.watchdogStop:
		return
	case <-s.cancelCh:
		return
	case <-timer2.C:
	}

	if s.hasHealthyAudio() {
		return
	}

	if s.onEvent != nil {
		s.onEvent(StreamEvent{
			Type:    "error",
			Code:    "audio-capture",
			Message: "未检测到麦克风音频输入，请检查系统麦克风权限或输入设备",
		})
	}
	s.Cancel()
}

func (s *darwinLiveSession) stopCaptureAndEndAudio() {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.tapActive.Store(false)
	withAutoreleasePool(func() {
		if s.engine != 0 {
			if s.tapInstalled {
				if inputNode := s.engine.Send(selInputNode); inputNode != 0 {
					msgSendRemoveTap(inputNode, selRemoveTapOnBus, uintptr(0))
				}
				s.tapInstalled = false
			}
			s.engine.Send(selStop)
		}
	})
	s.reqMu.RLock()
	req := s.currentReq
	if req != 0 {
		withAutoreleasePool(func() {
			req.Send(selEndAudio)
		})
	}
	s.reqMu.RUnlock()
}

func (s *darwinLiveSession) teardownResources() {
	s.teardownOnce.Do(func() {
		s.stopWatchdog()
		s.opMu.Lock()
		defer s.opMu.Unlock()

		s.tapActive.Store(false)
		s.reqMu.Lock()
		req := s.currentReq
		task := s.currentTask
		resultBlock := s.resultBlock
		s.currentReq = 0
		s.currentTask = 0
		s.resultBlock = 0
		s.taskGen++
		s.reqMu.Unlock()

		withAutoreleasePool(func() {
			if s.engine != 0 {
				if s.tapInstalled {
					if inputNode := s.engine.Send(selInputNode); inputNode != 0 {
						msgSendRemoveTap(inputNode, selRemoveTapOnBus, uintptr(0))
					}
					s.tapInstalled = false
				}
				s.engine.Send(selStop)
				s.engine.Send(selRelease)
				s.engine = 0
			}
			if req != 0 {
				req.Send(selEndAudio)
			}
			if task != 0 {
				task.Send(selCancel)
				task.Send(selRelease)
			}
			if req != 0 {
				req.Send(selRelease)
			}
			if s.recognizer != 0 {
				s.recognizer.Send(selRelease)
				s.recognizer = 0
			}
			if s.queue != 0 {
				s.queue.Send(selRelease)
				s.queue = 0
			}
		})

		if s.tapBlock != 0 {
			s.tapBlock.Release()
			s.tapBlock = 0
		}
		if resultBlock != 0 {
			resultBlock.Release()
		}
	})
}

func (s *darwinLiveSession) runLifecycle() {
	defer func() {
		s.teardownResources()
		if s.onEvent != nil {
			s.onEvent(StreamEvent{Type: "ended"})
		}
		close(s.done)
	}()

	select {
	case <-s.stopSig:
		s.stopWatchdog()
		s.textMu.Lock()
		s.stopping = true
		s.textMu.Unlock()

		s.stopCaptureAndEndAudio()

		flushTimer := time.NewTimer(liveStopFlushWait)
		cancelledDuringStop := false
		select {
		case <-s.finalCh:
		case <-s.cancelCh:
			cancelledDuringStop = true
		case <-s.ctx.Done():
			cancelledDuringStop = true
		case <-flushTimer.C:
		}
		flushTimer.Stop()

		if !cancelledDuringStop {
			s.textMu.Lock()
			residual := strings.TrimSpace(s.currentSegText)
			committed := s.committedText
			if residual != "" {
				combined := JoinTranscript(committed, residual)
				s.committedText = combined
				s.currentSegText = ""
				s.textMu.Unlock()
				if s.onEvent != nil {
					s.onEvent(StreamEvent{
						Type:    "transcript",
						Text:    combined,
						IsFinal: true,
					})
				}
			} else {
				s.textMu.Unlock()
			}
		}

	case <-s.cancelSig:
		s.textMu.Lock()
		s.cancelled = true
		s.textMu.Unlock()

	case <-s.ctx.Done():
		s.textMu.Lock()
		s.cancelled = true
		s.textMu.Unlock()
	}
}
