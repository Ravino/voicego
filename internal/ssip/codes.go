package ssip

// SSIP response codes. Numbers and exact text match speech-dispatcher's
// src/server/msg.h so libspeechd-based clients (spd-say, Orca, gorca) work
// against voicego unchanged. Cross-reference: speech-dispatcher commit
// 60b1e9ef, src/server/msg.h lines ~46–120.

const (
	CodeOK                = 200
	CodeOKLanguageSet     = 201
	CodeOKPrioritySet     = 202
	CodeOKRateSet         = 203
	CodeOKPitchSet        = 204
	CodeOKPunctuationSet  = 205
	CodeOKCapLetSet       = 206
	CodeOKSpellingSet     = 207
	CodeOKClientNameSet   = 208
	CodeOKVoiceSet        = 209
	CodeOKStopped         = 210
	CodeOKPaused          = 211
	CodeOKResumed         = 212
	CodeOKCancelled       = 213
	CodeOKTableSet        = 215
	CodeOKOutputModuleSet = 216
	CodeOKPauseContextSet = 217
	CodeOKVolumeSet       = 218
	CodeOKSsmlModeSet     = 219
	CodeOKNotificationSet = 220
	CodeOKCursorSetFirst  = 220
	CodeOKMessageQueued   = 225
	CodeOKSoundIconQueued = 226
	CodeOKMsgCancelled    = 227
	CodeOKReceivingData   = 230
	CodeOKBye             = 231
	CodeOKClientListSent  = 240
	CodeOKMsgsListSent    = 241
	CodeOKLastMsg         = 242
	CodeOKCursorPosRet    = 243
	CodeOKTableListSent   = 244
	CodeOKClientIDSent    = 245
	CodeOKMsgTextSent     = 246
	// CodeOKLanguageListSent (247) backs LIST LANGUAGES. speech-dispatcher has
	// no standard LANGUAGES reply code; 247 is the lone free slot in upstream's
	// 240–250 LIST family (240–246 + 248–250 are taken, 247 is the gap). voicego
	// reuses it for the LIST LANGUAGES verb (SPEC_V2 §7.5, D-V2-6). The wire
	// format reproduces the pre-pivot-snapshot LIST LANGUAGES exactly.
	CodeOKLanguageListSent = 247
	CodeOKHelpSent         = 248
	// CodeOKVoiceListSent (249) is the upstream-standard reply code for LIST
	// SYNTHESIS_VOICES (sd's C_OK_VOICES). The per-line wire format is
	// "249-NAME\tLANGUAGE\tVARIANT" terminated by "249 OK VOICE LIST SENT".
	CodeOKVoiceListSent   = 249
	CodeOKModulesListSent = 250
	CodeOKGet             = 251
	CodeOKInsideBlock     = 260
	CodeOKOutsideBlock    = 261
	CodeOKDebugging       = 262
	CodeOKPitchRangeSet   = 263

	// voicego X- extension success codes (Phase 3.7). The upstream
	// speech-dispatcher 2xx OK block runs 200–263 then jumps straight to 299
	// (CodeOKNotImplemented), leaving 264–298 entirely unassigned. voicego
	// reserves a small slice of that gap for its X- extension verbs so an
	// extension reply can never collide with an upstream code. These are NOT
	// part of upstream SSIP; a stock libspeechd client never sees them because
	// it never issues an X- verb.
	//
	//   CodeOKPong (280)         single-line reply to X-PING ("PONG" / "PONG <token>").
	//   CodeOKCapabilities (281) multi-line reply to X-CAPABILITIES (one
	//                            "key: value" capability per continuation line,
	//                            then the "281 OK CAPABILITIES" terminator).
	CodeOKPong         = 280
	CodeOKCapabilities = 281

	// voicego X- introspection success codes (Phase 3.8 / SPEC_V2 §7.2–7.3,
	// D-V2-6). The 282–284 slice continues the same 264–298 upstream gap the
	// 280/281 codes use, so an X- introspection reply can never collide with an
	// upstream SSIP code. These are FROZEN once landed (Orca-compat wire) and
	// reproduce the pre-pivot-snapshot wire formats exactly:
	//
	//   CodeOKEngineList (282)   reply to X-ENGINES: one "<name> enabled[ default]"
	//                            per continuation line, then "282 OK ENGINE LIST SENT".
	//   CodeOKLanguageList (283) reply to X-LANGUAGES <engine>: one
	//                            "<wire-code> <human-name>" per line, then
	//                            "283 OK LANGUAGE LIST SENT".
	//   CodeOKVoiceList (284)    reply to X-VOICES <engine> <language>: one
	//                            "<name> <gender> <preloaded|lazy>[ quality=N]"
	//                            per line, then "284 OK VOICE LIST SENT".
	CodeOKEngineList   = 282
	CodeOKLanguageList = 283
	CodeOKVoiceList    = 284

	CodeOKNotImplemented = 299

	CodeEventIndexMark = 700
	CodeEventBegin     = 701
	CodeEventEnd       = 702
	CodeEventCancelled = 703
	CodeEventPaused    = 704
	CodeEventResumed   = 705

	CodeErrNoClient               = 401
	CodeErrNoSuchClient           = 402
	CodeErrNoMessage              = 403
	CodeErrPosLow                 = 404
	CodeErrPosHigh                = 405
	CodeErrIDNotExist             = 406
	CodeErrUnknownICON            = 407
	CodeErrInvalidParameter       = 410
	CodeErrInvalidCommand         = 411
	CodeErrInvalidEncoding        = 412
	CodeErrMissingParameter       = 413
	CodeErrParamNotUnique         = 414
	CodeErrParamNotInt            = 415
	CodeErrPriorityNoValue        = 416
	CodeErrParamInvalid           = 417
	CodeErrCouldntSetPriority     = 418
	CodeErrCouldntSetTable        = 419
	CodeErrUnknownCommand         = 420
	CodeErrCouldntSetClientName   = 421
	CodeErrCouldntSetOutputModule = 422
	CodeErrCouldntSetLanguage     = 423
	CodeErrCouldntSetPunctuation  = 424
	CodeErrCouldntSetSpelling     = 425
	CodeErrCouldntSetCapLet       = 426
	CodeErrCouldntSetVoice        = 427
	CodeErrCouldntSetRate         = 428
	CodeErrCouldntSetPitch        = 429
	CodeErrCouldntSetVolume       = 430
	CodeErrNoSndIcons             = 431
	CodeErrCouldntSetPauseContext = 432
	CodeErrUnknownICONSet         = 433
	CodeErrCouldntSetSsmlMode     = 434
	CodeErrCouldntSetNotification = 435
	CodeErrCouldntSetDebugging    = 436
	CodeErrCouldntSetPitchRange   = 437
	CodeErrNotImplemented         = 500
	CodeErrInternal               = 502
	// CodeErrEngineDead (503) is the one additive v2 SSIP wire code (SPEC_V2
	// §1.6, §6, D-V2-5): a SPEAK routed to an engine the supervisor has marked
	// DEAD (restart budget exhausted) is refused with "503 ERR ENGINE_DEAD"
	// before any gRPC call, distinct from the transient/internal 502. It sits in
	// the 5xx server-error band immediately after 502, where a stock libspeechd
	// client (which branches on the leading 5) treats it as a module error
	// exactly like 502 — so it does not break the FROZEN-wire contract. All
	// OTHER plugin-layer failures (synth error, crash mid-stream, deadline,
	// unknown voice) keep mapping to 502.
	CodeErrEngineDead = 503

	// Canonical upstream speech-dispatcher reply codes (SSIP conformance
	// contract C-1, profile [ssip] reply_code_profile = "upstream", the
	// default). These live alongside the legacy voicego 4xx family above,
	// which is retained for the deprecated "legacy" profile. Phrases follow
	// upstream msg.h; see docs/WIRE_DIVERGENCES.md.
	CodeCanonicalCouldntSetPriority     = 301
	CodeCanonicalCouldntSetLanguage     = 302
	CodeCanonicalCouldntSetRate         = 303
	CodeCanonicalCouldntSetPitch        = 304
	CodeCanonicalCouldntSetPunctuation  = 305
	CodeCanonicalCouldntSetCapLet       = 306
	CodeCanonicalCouldntSetSpelling     = 308
	CodeCanonicalCouldntSetVoice        = 309
	CodeCanonicalCouldntSetClientName   = 311
	CodeCanonicalCouldntSetOutputModule = 312
	CodeCanonicalCouldntSetPauseContext = 313
	CodeCanonicalCouldntSetVolume       = 314
	CodeCanonicalCouldntSetSsmlMode     = 315
	CodeCanonicalCouldntSetNotification = 316
	CodeCanonicalCouldntSetDebugging    = 317
	// BLOCK grouping reply codes (ADR-0009 §7.2). The legacy reply profile
	// reuses these same numeric codes; upstream has no 4xx legacy equivalents.
	CodeCanonicalAlreadyInsideBlock    = 330
	CodeCanonicalAlreadyOutsideBlock   = 331
	CodeCanonicalNotAllowedInsideBlock = 332
	CodeCanonicalCouldntSetPitchRange  = 340

	CodeCanonicalNotYetImplemented = 380
	CodeCanonicalUnknownPriority   = 408
	CodeCanonicalInvalidCommand    = 500
	CodeCanonicalInvalidEncoding   = 501
	CodeCanonicalMissingParameter  = 510
	CodeCanonicalParamNotNumber    = 511
	CodeCanonicalParamNotOnOff     = 513
	CodeCanonicalParamInvalid      = 514
)
