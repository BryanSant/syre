//go:build linux

package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"unsafe"

	"github.com/ebitengine/purego"
)

// The GTK and WebKitGTK functions the app calls, loaded at run time with purego (no
// cgo: syre-app builds with CGO_ENABLED=0). webkitgtk-6.0 comes with GTK 4,
// webkit2gtk-4.1 and 4.0 with GTK 3; the few calls that differ have one variable per
// API.

// webkitLib is one WebKitGTK API the app can use.
type webkitLib struct {
	api  string // "6.0", "4.1", "4.0"
	file string
	gtk4 bool
}

var webkitLibs = []webkitLib{
	{"6.0", "libwebkitgtk-6.0.so.4", true},
	{"4.1", "libwebkit2gtk-4.1.so.0", false},
	{"4.0", "libwebkit2gtk-4.0.so.37", false},
}

// envWebKit forces one API ("6.0", "4.1" or "4.0"), for testing.
const envWebKit = "SYRE_APP_WEBKIT"

var (
	gMainLoopNew        func(ctx uintptr, running int32) uintptr
	gMainLoopRun        func(loop uintptr)
	gMainLoopQuit       func(loop uintptr)
	gIdleAdd            func(fn, data uintptr) uint32
	gSetPrgname         func(name string)
	gSetApplicationName func(name string)
	gFree               func(p uintptr)
	gSignalConnectData  func(instance uintptr, signal string, handler, data, destroy uintptr, flags int32) uint64
	gObjectUnref        func(obj uintptr)
	// g_object_new(type, name1, value1, name2, value2, NULL): C varargs, which take
	// the same registers as fixed arguments on amd64 (AL = 0) and Linux arm64.
	gObjectNew2 func(gtype uintptr, name1 string, value1 uintptr, name2 string, value2 uintptr, end uintptr) uintptr

	gtkWindowSetTitle       func(win uintptr, title string)
	gtkWindowSetIconName    func(win uintptr, name string)
	gtkWindowSetDefaultSize func(win uintptr, w, h int32)
	gtkWindowMaximize       func(win uintptr)
	gtkWindowIsMaximized    func(win uintptr) int32
	gtkWindowPresent        func(win uintptr)
	gtkWindowSetStartupID   func(win uintptr, id string)

	// GTK 4.
	gtk4InitCheck                         func() int32
	gtk4WindowNew                         func() uintptr
	gtkWindowSetChild                     func(win, child uintptr)
	gtkWidgetGetWidth                     func(w uintptr) int32
	gtkWidgetGetHeight                    func(w uintptr) int32
	gtkEventControllerKeyNew              func() uintptr
	gtkEventControllerSetPropagationPhase func(ctrl uintptr, phase int32)
	gtkWidgetAddController                func(w, ctrl uintptr)

	// GTK 3.
	gtk3InitCheck         func(argc, argv uintptr) int32
	gtk3WindowNew         func(kind int32) uintptr
	gtkContainerAdd       func(container, child uintptr)
	gtkWidgetShowAll      func(w uintptr)
	gtkWindowGetSize      func(win uintptr, w, h *int32)
	gtkWindowGetPosition  func(win uintptr, x, y *int32)
	gtkWindowMove         func(win uintptr, x, y int32)
	gdkEventGetKeyval     func(event uintptr, keyval *uint32) int32
	gdkEventGetState      func(event uintptr, state *uint32) int32
	gdkSetProgramClass    func(name string)
	gdkSetAllowedBackends func(backends string)

	webkitWebViewGetType                   func() uintptr
	webkitUserContentManagerNew            func() uintptr
	webkitRegisterScriptMessageHandler6    func(ucm uintptr, name string, world uintptr) int32
	webkitRegisterScriptMessageHandler4    func(ucm uintptr, name string) int32
	webkitUserScriptNew                    func(source string, frames, when int32, allow, block uintptr) uintptr
	webkitUserContentManagerAddScript      func(ucm, script uintptr)
	webkitUserScriptUnref                  func(script uintptr)
	webkitWebViewGetSettings               func(view uintptr) uintptr
	webkitSettingsSetUserAgentWithAppInfo  func(settings uintptr, name, version string)
	webkitSettingsSetEnableDeveloperExtras func(settings uintptr, on int32)
	webkitSettingsSetBackForwardGestures   func(settings uintptr, on int32)
	webkitWebViewLoadURI                   func(view uintptr, uri string)
	webkitWebViewLoadHTML                  func(view uintptr, html, base string)
	webkitWebViewReload                    func(view uintptr)
	webkitWebViewExecuteEditingCommand     func(view uintptr, command string)
	webkitWebViewGetURI                    func(view uintptr) uintptr
	webkitWebViewEvaluateJavascript        func(view uintptr, script string, length int, world, source, cancel, cb, data uintptr)
	webkitWebViewRunJavascript             func(view uintptr, script string, cancel, cb, data uintptr)
	webkitNavigationDecisionGetAction      func(decision uintptr) uintptr
	webkitNavigationActionGetRequest       func(action uintptr) uintptr
	webkitNavigationActionGetType          func(action uintptr) int32
	webkitNavigationActionIsUserGesture    func(action uintptr) int32
	webkitResponseDecisionIsMainFrameMain  func(decision uintptr) int32
	webkitResponseDecisionGetResponse      func(decision uintptr) uintptr
	webkitURIResponseGetURI                func(resp uintptr) uintptr
	webkitURIRequestGetURI                 func(req uintptr) uintptr
	webkitPolicyDecisionIgnore             func(decision uintptr)
	webkitPolicyDecisionUse                func(decision uintptr)
	jscValueToString                       func(value uintptr) uintptr
	webkitJavascriptResultGetJSValue       func(result uintptr) uintptr
	webkitCookieManagerSetPersistent       func(cm uintptr, file string, storage int32)

	// webkitgtk-6.0.
	webkitNetworkSessionNew              func(data, cache string) uintptr
	webkitNetworkSessionGetCookieManager func(session uintptr) uintptr

	// webkit2gtk-4.x.
	webkitWebsiteDataManagerNew        func(name1, value1, name2, value2 string, end uintptr) uintptr
	webkitWebContextNewWithDataManager func(manager uintptr) uintptr
	webkitWebContextGetCookieManager   func(ctx uintptr) uintptr
)

// WebKit enums.
const (
	policyNavigationAction = 0 // WEBKIT_POLICY_DECISION_TYPE_NAVIGATION_ACTION
	policyNewWindowAction  = 1 // WEBKIT_POLICY_DECISION_TYPE_NEW_WINDOW_ACTION
	policyResponse         = 2 // WEBKIT_POLICY_DECISION_TYPE_RESPONSE
	injectTopFrame         = 1 // WEBKIT_USER_CONTENT_INJECT_TOP_FRAME
	injectAtDocumentStart  = 0 // WEBKIT_USER_SCRIPT_INJECT_AT_DOCUMENT_START
	cookieStorageSQLite    = 1 // WEBKIT_COOKIE_PERSISTENT_STORAGE_SQLITE
	gtkPhaseCapture        = 1 // GTK_PHASE_CAPTURE
	gdkShiftMask           = 1 << 0
	gdkControlMask         = 1 << 2
	gConnectAfter          = 1 // G_CONNECT_AFTER
)

// hasResponseCheck: webkit_response_policy_decision_is_main_frame_main_resource
// (2.40 and later), which tells the main frame's responses from subframes'.
var hasResponseCheck bool

// hasEvaluateJavascript: webkit_web_view_evaluate_javascript (6.0, 4.x from 2.40);
// older 4.x only has run_javascript.
var hasEvaluateJavascript bool

// loadWebKit loads the first WebKitGTK that works ($SYRE_APP_WEBKIT forces one).
func loadWebKit() (webkitLib, error) {
	want := strings.TrimSpace(os.Getenv(envWebKit))
	var errs []error
	for _, lib := range webkitLibs {
		if want != "" && want != lib.api {
			continue
		}
		h, err := purego.Dlopen(lib.file, purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if err := bind(h, lib); err != nil {
			// GTK 3 and GTK 4 cannot share a process: a broken 6.0 is not followed by
			// 4.1.
			return webkitLib{}, fmt.Errorf("%s: %w", lib.file, err)
		}
		return lib, nil
	}
	if len(errs) == 0 {
		return webkitLib{}, fmt.Errorf("no WebKitGTK %q (%s)", want, envWebKit)
	}
	return webkitLib{}, errors.Join(errs...)
}

// bind resolves every function through h (the WebKitGTK library: dlsym also searches
// its dependencies, GTK, GLib and JavaScriptCore).
func bind(h uintptr, lib webkitLib) error {
	var missing []string
	reg := func(fptr any, name string) {
		p, err := purego.Dlsym(h, name)
		if err != nil || p == 0 {
			missing = append(missing, name)
			return
		}
		purego.RegisterFunc(fptr, p)
	}
	optional := func(fptr any, name string) bool {
		p, err := purego.Dlsym(h, name)
		if err != nil || p == 0 {
			return false
		}
		purego.RegisterFunc(fptr, p)
		return true
	}

	reg(&gMainLoopNew, "g_main_loop_new")
	reg(&gMainLoopRun, "g_main_loop_run")
	reg(&gMainLoopQuit, "g_main_loop_quit")
	reg(&gIdleAdd, "g_idle_add")
	reg(&gSetPrgname, "g_set_prgname")
	reg(&gSetApplicationName, "g_set_application_name")
	reg(&gFree, "g_free")
	reg(&gSignalConnectData, "g_signal_connect_data")
	reg(&gObjectUnref, "g_object_unref")
	reg(&gObjectNew2, "g_object_new")

	reg(&gtkWindowSetTitle, "gtk_window_set_title")
	reg(&gtkWindowSetIconName, "gtk_window_set_icon_name")
	reg(&gtkWindowSetDefaultSize, "gtk_window_set_default_size")
	reg(&gtkWindowMaximize, "gtk_window_maximize")
	reg(&gtkWindowIsMaximized, "gtk_window_is_maximized")
	reg(&gtkWindowPresent, "gtk_window_present")
	reg(&gtkWindowSetStartupID, "gtk_window_set_startup_id")
	reg(&gdkSetAllowedBackends, "gdk_set_allowed_backends")
	if lib.gtk4 {
		reg(&gtk4InitCheck, "gtk_init_check")
		reg(&gtk4WindowNew, "gtk_window_new")
		reg(&gtkWindowSetChild, "gtk_window_set_child")
		reg(&gtkWidgetGetWidth, "gtk_widget_get_width")
		reg(&gtkWidgetGetHeight, "gtk_widget_get_height")
		reg(&gtkEventControllerKeyNew, "gtk_event_controller_key_new")
		reg(&gtkEventControllerSetPropagationPhase, "gtk_event_controller_set_propagation_phase")
		reg(&gtkWidgetAddController, "gtk_widget_add_controller")
		reg(&webkitRegisterScriptMessageHandler6, "webkit_user_content_manager_register_script_message_handler")
		reg(&webkitNetworkSessionNew, "webkit_network_session_new")
		reg(&webkitNetworkSessionGetCookieManager, "webkit_network_session_get_cookie_manager")
	} else {
		reg(&gtk3InitCheck, "gtk_init_check")
		reg(&gtk3WindowNew, "gtk_window_new")
		reg(&gtkContainerAdd, "gtk_container_add")
		reg(&gtkWidgetShowAll, "gtk_widget_show_all")
		reg(&gtkWindowGetSize, "gtk_window_get_size")
		reg(&gtkWindowGetPosition, "gtk_window_get_position")
		reg(&gtkWindowMove, "gtk_window_move")
		reg(&gdkEventGetKeyval, "gdk_event_get_keyval")
		reg(&gdkEventGetState, "gdk_event_get_state")
		reg(&gdkSetProgramClass, "gdk_set_program_class")
		reg(&webkitRegisterScriptMessageHandler4, "webkit_user_content_manager_register_script_message_handler")
		reg(&webkitJavascriptResultGetJSValue, "webkit_javascript_result_get_js_value")
		reg(&webkitWebsiteDataManagerNew, "webkit_website_data_manager_new")
		reg(&webkitWebContextNewWithDataManager, "webkit_web_context_new_with_website_data_manager")
		reg(&webkitWebContextGetCookieManager, "webkit_web_context_get_cookie_manager")
	}

	reg(&webkitWebViewGetType, "webkit_web_view_get_type")
	reg(&webkitUserContentManagerNew, "webkit_user_content_manager_new")
	reg(&webkitUserScriptNew, "webkit_user_script_new")
	reg(&webkitUserContentManagerAddScript, "webkit_user_content_manager_add_script")
	reg(&webkitUserScriptUnref, "webkit_user_script_unref")
	reg(&webkitWebViewGetSettings, "webkit_web_view_get_settings")
	reg(&webkitSettingsSetUserAgentWithAppInfo, "webkit_settings_set_user_agent_with_application_details")
	reg(&webkitSettingsSetEnableDeveloperExtras, "webkit_settings_set_enable_developer_extras")
	optional(&webkitSettingsSetBackForwardGestures, "webkit_settings_set_enable_back_forward_navigation_gestures")
	reg(&webkitWebViewLoadURI, "webkit_web_view_load_uri")
	reg(&webkitWebViewLoadHTML, "webkit_web_view_load_html")
	reg(&webkitWebViewReload, "webkit_web_view_reload")
	reg(&webkitWebViewExecuteEditingCommand, "webkit_web_view_execute_editing_command")
	reg(&webkitWebViewGetURI, "webkit_web_view_get_uri")
	hasEvaluateJavascript = optional(&webkitWebViewEvaluateJavascript, "webkit_web_view_evaluate_javascript")
	if !hasEvaluateJavascript {
		reg(&webkitWebViewRunJavascript, "webkit_web_view_run_javascript")
	}
	reg(&webkitNavigationDecisionGetAction, "webkit_navigation_policy_decision_get_navigation_action")
	reg(&webkitNavigationActionGetRequest, "webkit_navigation_action_get_request")
	reg(&webkitNavigationActionGetType, "webkit_navigation_action_get_navigation_type")
	reg(&webkitNavigationActionIsUserGesture, "webkit_navigation_action_is_user_gesture")
	// 2.40 and later: without it, every navigation action is policed (subframes too).
	hasResponseCheck = optional(&webkitResponseDecisionIsMainFrameMain, "webkit_response_policy_decision_is_main_frame_main_resource")
	reg(&webkitResponseDecisionGetResponse, "webkit_response_policy_decision_get_response")
	reg(&webkitURIResponseGetURI, "webkit_uri_response_get_uri")
	reg(&webkitURIRequestGetURI, "webkit_uri_request_get_uri")
	reg(&webkitPolicyDecisionIgnore, "webkit_policy_decision_ignore")
	reg(&webkitPolicyDecisionUse, "webkit_policy_decision_use")
	reg(&jscValueToString, "jsc_value_to_string")
	reg(&webkitCookieManagerSetPersistent, "webkit_cookie_manager_set_persistent_storage")

	if len(missing) > 0 {
		return fmt.Errorf("missing %s", strings.Join(missing, ", "))
	}
	return nil
}

// goString copies a NUL-terminated C string ("" for NULL).
func goString(p uintptr) string {
	if p == 0 {
		return ""
	}
	// p is C memory, never moved by Go's collector.
	ptr := *(*unsafe.Pointer)(unsafe.Pointer(&p))
	n := 0
	for *(*byte)(unsafe.Add(ptr, n)) != 0 {
		n++
	}
	return string(unsafe.Slice((*byte)(ptr), n))
}

// connect is g_signal_connect.
func connect(instance uintptr, signal string, handler uintptr) {
	gSignalConnectData(instance, signal, handler, 0, 0, 0)
}
