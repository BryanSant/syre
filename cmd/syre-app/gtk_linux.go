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
	gObjectNew2   func(gtype uintptr, name1 string, value1 uintptr, name2 string, value2 uintptr, end uintptr) uintptr
	gObjectGetPtr func(obj uintptr, prop string, out *uintptr, end uintptr)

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

	// GTK 4 overlay title bar (GNOME, Budgie, Pantheon).
	gtkWindowSetTitlebar        func(win, titlebar uintptr)
	gtkWindowUnmaximize         func(win uintptr)
	gtkWindowMinimize           func(win uintptr)
	gtkWindowIsFullscreen       func(win uintptr) int32
	gtkBoxNew                   func(orientation, spacing int32) uintptr
	gtkOverlayNew               func() uintptr
	gtkOverlaySetChild          func(overlay, child uintptr)
	gtkOverlayAddOverlay        func(overlay, widget uintptr)
	gtkWindowControlsNew        func(side int32) uintptr
	gtkWindowControlsGetEmpty   func(controls uintptr) int32
	gtkWidgetSetVisible         func(w uintptr, visible int32)
	gtkWidgetSetHalign          func(w uintptr, align int32)
	gtkWidgetSetValign          func(w uintptr, align int32)
	gtkWidgetSetMarginTop       func(w uintptr, margin int32)
	gtkWidgetSetMarginStart     func(w uintptr, margin int32)
	gtkWidgetSetMarginEnd       func(w uintptr, margin int32)
	gtkWidgetMeasure            func(w uintptr, orientation, forSize int32, min, nat, minBase, natBase *int32)
	gtkSettingsGetDefault       func() uintptr
	gtkNativeGetSurface         func(native uintptr) uintptr
	gtkEventControllerLegacyNew func() uintptr
	gdkEventGetEventType        func(event uintptr) int32
	gdkButtonEventGetButton     func(event uintptr) uint32
	gdkEventGetDevice           func(event uintptr) uintptr
	gdkEventGetTime             func(event uintptr) uint32
	gdkEventGetPosition         func(event uintptr, x, y *float64) int32
	gdkToplevelBeginMove        func(toplevel, device uintptr, button int32, x, y float64, timestamp uint32)
	webkitWebViewGetZoomLevel   func(view uintptr) float64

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
	webkitWebViewGetContext                func(view uintptr) uintptr
	webkitWebContextSetSpellChecking       func(ctx uintptr, enabled int32)
	webkitWebContextSetSpellCheckingLangs  func(ctx uintptr, langs uintptr)
	webkitContextMenuGetNItems             func(menu uintptr) uint32
	webkitContextMenuGetItemAtPosition     func(menu uintptr, pos uint32) uintptr
	webkitContextMenuRemove                func(menu, item uintptr)
	webkitContextMenuItemGetStockAction    func(item uintptr) int32
	webkitContextMenuItemIsSeparator       func(item uintptr) int32
	webkitHitTestResultContextIsEditable   func(hit uintptr) int32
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
	webkitWebViewReloadBypassCache         func(view uintptr)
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
	policyNavigationAction   = 0 // WEBKIT_POLICY_DECISION_TYPE_NAVIGATION_ACTION
	policyNewWindowAction    = 1 // WEBKIT_POLICY_DECISION_TYPE_NEW_WINDOW_ACTION
	policyResponse           = 2 // WEBKIT_POLICY_DECISION_TYPE_RESPONSE
	injectTopFrame           = 1 // WEBKIT_USER_CONTENT_INJECT_TOP_FRAME
	injectAtDocumentStart    = 0 // WEBKIT_USER_SCRIPT_INJECT_AT_DOCUMENT_START
	cookieStorageSQLite      = 1 // WEBKIT_COOKIE_PERSISTENT_STORAGE_SQLITE
	gtkPhaseCapture          = 1 // GTK_PHASE_CAPTURE
	gtkOrientationHorizontal = 0 // GTK_ORIENTATION_HORIZONTAL
	gtkOrientationVertical   = 1 // GTK_ORIENTATION_VERTICAL
	gtkPackStart             = 0 // GTK_PACK_START
	gtkPackEnd               = 1 // GTK_PACK_END
	gtkAlignStart            = 1 // GTK_ALIGN_START
	gtkAlignEnd              = 2 // GTK_ALIGN_END
	gdkButtonPress           = 2 // GDK_BUTTON_PRESS (GTK 4)
	gdkShiftMask             = 1 << 0
	gdkControlMask           = 1 << 2
	gConnectAfter            = 1 // G_CONNECT_AFTER
	webkitLoadFinished       = 3 // WEBKIT_LOAD_FINISHED
)

// hasResponseCheck: webkit_response_policy_decision_is_main_frame_main_resource
// (2.40 and later), which tells the main frame's responses from subframes'.
var hasResponseCheck bool

// hasEvaluateJavascript: webkit_web_view_evaluate_javascript (6.0, 4.x from 2.40);
// older 4.x only has run_javascript.
var hasEvaluateJavascript bool

// hasGTK4Overlay: all GTK 4 symbols needed for the overlay title bar resolved.
var hasGTK4Overlay bool

// hasSpellCheck: WebKitGTK spell-checking context APIs resolved.
var hasSpellCheck bool

// hasSpellCheckMenu: WebKitGTK context-menu filtering APIs resolved.
var hasSpellCheckMenu bool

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
	b := &binder{h: h}
	b.bindCommon()
	if lib.gtk4 {
		b.bindGTK4()
	} else {
		b.bindGTK3()
	}
	b.bindWebKit()

	if len(b.missing) > 0 {
		return fmt.Errorf("missing %s", strings.Join(b.missing, ", "))
	}
	return nil
}

// binder resolves functions through the library handle h, listing the required ones it
// could not find.
type binder struct {
	h       uintptr
	missing []string
}

// reg registers the required function name into fptr.
func (b *binder) reg(fptr any, name string) {
	p, err := purego.Dlsym(b.h, name)
	if err != nil || p == 0 {
		b.missing = append(b.missing, name)
		return
	}
	purego.RegisterFunc(fptr, p)
}

// optional registers the function name into fptr when the library has it.
func (b *binder) optional(fptr any, name string) bool {
	p, err := purego.Dlsym(b.h, name)
	if err != nil || p == 0 {
		return false
	}
	purego.RegisterFunc(fptr, p)
	return true
}

// bindCommon binds the GLib and GTK functions both GTK versions have.
func (b *binder) bindCommon() {
	b.reg(&gMainLoopNew, "g_main_loop_new")
	b.reg(&gMainLoopRun, "g_main_loop_run")
	b.reg(&gMainLoopQuit, "g_main_loop_quit")
	b.reg(&gIdleAdd, "g_idle_add")
	b.reg(&gSetPrgname, "g_set_prgname")
	b.reg(&gSetApplicationName, "g_set_application_name")
	b.reg(&gFree, "g_free")
	b.reg(&gSignalConnectData, "g_signal_connect_data")
	b.reg(&gObjectUnref, "g_object_unref")
	b.reg(&gObjectNew2, "g_object_new")

	b.reg(&gtkWindowSetTitle, "gtk_window_set_title")
	b.reg(&gtkWindowSetIconName, "gtk_window_set_icon_name")
	b.reg(&gtkWindowSetDefaultSize, "gtk_window_set_default_size")
	b.reg(&gtkWindowMaximize, "gtk_window_maximize")
	b.reg(&gtkWindowIsMaximized, "gtk_window_is_maximized")
	b.reg(&gtkWindowPresent, "gtk_window_present")
	b.reg(&gtkWindowSetStartupID, "gtk_window_set_startup_id")
	b.reg(&gdkSetAllowedBackends, "gdk_set_allowed_backends")
}

// bindGTK4 binds the GTK 4 (WebKitGTK 6.0) functions, and the overlay title bar's when
// they are all there.
func (b *binder) bindGTK4() {
	b.reg(&gtk4InitCheck, "gtk_init_check")
	b.reg(&gtk4WindowNew, "gtk_window_new")
	b.reg(&gtkWindowSetChild, "gtk_window_set_child")
	b.reg(&gtkWidgetGetWidth, "gtk_widget_get_width")
	b.reg(&gtkWidgetGetHeight, "gtk_widget_get_height")
	b.reg(&gtkEventControllerKeyNew, "gtk_event_controller_key_new")
	b.reg(&gtkEventControllerSetPropagationPhase, "gtk_event_controller_set_propagation_phase")
	b.reg(&gtkWidgetAddController, "gtk_widget_add_controller")
	b.reg(&webkitRegisterScriptMessageHandler6, "webkit_user_content_manager_register_script_message_handler")
	b.reg(&webkitNetworkSessionNew, "webkit_network_session_new")
	b.reg(&webkitNetworkSessionGetCookieManager, "webkit_network_session_get_cookie_manager")

	hasGTK4Overlay = b.optional(&gObjectGetPtr, "g_object_get") &&
		b.optional(&gtkWindowSetTitlebar, "gtk_window_set_titlebar") &&
		b.optional(&gtkWindowUnmaximize, "gtk_window_unmaximize") &&
		b.optional(&gtkWindowMinimize, "gtk_window_minimize") &&
		b.optional(&gtkWindowIsFullscreen, "gtk_window_is_fullscreen") &&
		b.optional(&gtkBoxNew, "gtk_box_new") &&
		b.optional(&gtkOverlayNew, "gtk_overlay_new") &&
		b.optional(&gtkOverlaySetChild, "gtk_overlay_set_child") &&
		b.optional(&gtkOverlayAddOverlay, "gtk_overlay_add_overlay") &&
		b.optional(&gtkWindowControlsNew, "gtk_window_controls_new") &&
		b.optional(&gtkWindowControlsGetEmpty, "gtk_window_controls_get_empty") &&
		b.optional(&gtkWidgetSetVisible, "gtk_widget_set_visible") &&
		b.optional(&gtkWidgetSetHalign, "gtk_widget_set_halign") &&
		b.optional(&gtkWidgetSetValign, "gtk_widget_set_valign") &&
		b.optional(&gtkWidgetSetMarginTop, "gtk_widget_set_margin_top") &&
		b.optional(&gtkWidgetSetMarginStart, "gtk_widget_set_margin_start") &&
		b.optional(&gtkWidgetSetMarginEnd, "gtk_widget_set_margin_end") &&
		b.optional(&gtkWidgetMeasure, "gtk_widget_measure") &&
		b.optional(&gtkSettingsGetDefault, "gtk_settings_get_default") &&
		b.optional(&gtkNativeGetSurface, "gtk_native_get_surface") &&
		b.optional(&gtkEventControllerLegacyNew, "gtk_event_controller_legacy_new") &&
		b.optional(&gdkEventGetEventType, "gdk_event_get_event_type") &&
		b.optional(&gdkButtonEventGetButton, "gdk_button_event_get_button") &&
		b.optional(&gdkEventGetDevice, "gdk_event_get_device") &&
		b.optional(&gdkEventGetTime, "gdk_event_get_time") &&
		b.optional(&gdkEventGetPosition, "gdk_event_get_position") &&
		b.optional(&gdkToplevelBeginMove, "gdk_toplevel_begin_move")
	b.optional(&webkitWebViewGetZoomLevel, "webkit_web_view_get_zoom_level")
}

// bindGTK3 binds the GTK 3 (WebKitGTK 4.x) functions.
func (b *binder) bindGTK3() {
	b.reg(&gtk3InitCheck, "gtk_init_check")
	b.reg(&gtk3WindowNew, "gtk_window_new")
	b.reg(&gtkContainerAdd, "gtk_container_add")
	b.reg(&gtkWidgetShowAll, "gtk_widget_show_all")
	b.reg(&gtkWindowGetSize, "gtk_window_get_size")
	b.reg(&gtkWindowGetPosition, "gtk_window_get_position")
	b.reg(&gtkWindowMove, "gtk_window_move")
	b.reg(&gdkEventGetKeyval, "gdk_event_get_keyval")
	b.reg(&gdkEventGetState, "gdk_event_get_state")
	b.reg(&gdkSetProgramClass, "gdk_set_program_class")
	b.reg(&webkitRegisterScriptMessageHandler4, "webkit_user_content_manager_register_script_message_handler")
	b.reg(&webkitJavascriptResultGetJSValue, "webkit_javascript_result_get_js_value")
	b.reg(&webkitWebsiteDataManagerNew, "webkit_website_data_manager_new")
	b.reg(&webkitWebContextNewWithDataManager, "webkit_web_context_new_with_website_data_manager")
	b.reg(&webkitWebContextGetCookieManager, "webkit_web_context_get_cookie_manager")
}

// bindWebKit binds the WebKitGTK and JavaScriptCore functions, noting the optional
// features the library has.
func (b *binder) bindWebKit() {
	b.reg(&webkitWebViewGetType, "webkit_web_view_get_type")
	hasSpellCheck = b.optional(&webkitWebViewGetContext, "webkit_web_view_get_context") &&
		b.optional(&webkitWebContextSetSpellChecking, "webkit_web_context_set_spell_checking_enabled") &&
		b.optional(&webkitWebContextSetSpellCheckingLangs, "webkit_web_context_set_spell_checking_languages")
	hasSpellCheckMenu = b.optional(&webkitContextMenuGetNItems, "webkit_context_menu_get_n_items") &&
		b.optional(&webkitContextMenuGetItemAtPosition, "webkit_context_menu_get_item_at_position") &&
		b.optional(&webkitContextMenuRemove, "webkit_context_menu_remove") &&
		b.optional(&webkitContextMenuItemGetStockAction, "webkit_context_menu_item_get_stock_action") &&
		b.optional(&webkitContextMenuItemIsSeparator, "webkit_context_menu_item_is_separator") &&
		b.optional(&webkitHitTestResultContextIsEditable, "webkit_hit_test_result_context_is_editable")
	b.reg(&webkitUserContentManagerNew, "webkit_user_content_manager_new")
	b.reg(&webkitUserScriptNew, "webkit_user_script_new")
	b.reg(&webkitUserContentManagerAddScript, "webkit_user_content_manager_add_script")
	b.reg(&webkitUserScriptUnref, "webkit_user_script_unref")
	b.reg(&webkitWebViewGetSettings, "webkit_web_view_get_settings")
	b.reg(&webkitSettingsSetUserAgentWithAppInfo, "webkit_settings_set_user_agent_with_application_details")
	b.reg(&webkitSettingsSetEnableDeveloperExtras, "webkit_settings_set_enable_developer_extras")
	b.optional(&webkitSettingsSetBackForwardGestures, "webkit_settings_set_enable_back_forward_navigation_gestures")
	b.reg(&webkitWebViewLoadURI, "webkit_web_view_load_uri")
	b.reg(&webkitWebViewLoadHTML, "webkit_web_view_load_html")
	b.reg(&webkitWebViewReload, "webkit_web_view_reload")
	b.reg(&webkitWebViewReloadBypassCache, "webkit_web_view_reload_bypass_cache")
	b.reg(&webkitWebViewExecuteEditingCommand, "webkit_web_view_execute_editing_command")
	b.reg(&webkitWebViewGetURI, "webkit_web_view_get_uri")
	hasEvaluateJavascript = b.optional(&webkitWebViewEvaluateJavascript, "webkit_web_view_evaluate_javascript")
	if !hasEvaluateJavascript {
		b.reg(&webkitWebViewRunJavascript, "webkit_web_view_run_javascript")
	}
	b.reg(&webkitNavigationDecisionGetAction, "webkit_navigation_policy_decision_get_navigation_action")
	b.reg(&webkitNavigationActionGetRequest, "webkit_navigation_action_get_request")
	b.reg(&webkitNavigationActionGetType, "webkit_navigation_action_get_navigation_type")
	b.reg(&webkitNavigationActionIsUserGesture, "webkit_navigation_action_is_user_gesture")
	// 2.40 and later: without it, every navigation action is policed (subframes too).
	hasResponseCheck = b.optional(&webkitResponseDecisionIsMainFrameMain, "webkit_response_policy_decision_is_main_frame_main_resource")
	b.reg(&webkitResponseDecisionGetResponse, "webkit_response_policy_decision_get_response")
	b.reg(&webkitURIResponseGetURI, "webkit_uri_response_get_uri")
	b.reg(&webkitURIRequestGetURI, "webkit_uri_request_get_uri")
	b.reg(&webkitPolicyDecisionIgnore, "webkit_policy_decision_ignore")
	b.reg(&webkitPolicyDecisionUse, "webkit_policy_decision_use")
	b.reg(&jscValueToString, "jsc_value_to_string")
	b.reg(&webkitCookieManagerSetPersistent, "webkit_cookie_manager_set_persistent_storage")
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
