//go:build android && cgo

package main

/*
#include <jni.h>
#include <stdlib.h>

static jstring st_new_jstring(JNIEnv *env, const char *s) {
    return (*env)->NewStringUTF(env, s ? s : "");
}

static const char *st_get_jstring(JNIEnv *env, jstring s) {
    if (!s) return NULL;
    return (*env)->GetStringUTFChars(env, s, NULL);
}

static void st_release_jstring(JNIEnv *env, jstring s, const char *utf) {
    if (s && utf) (*env)->ReleaseStringUTFChars(env, s, utf);
}
*/
import "C"
import "unsafe"

//export Java_info_loveyu_mfca_plugin_SyncthingPluginCore_nativeGetVersion
func Java_info_loveyu_mfca_plugin_SyncthingPluginCore_nativeGetVersion(env *C.JNIEnv, obj C.jobject) C.jstring {
	_ = obj
	cs := C.CString(pluginVersionString())
	defer C.free(unsafe.Pointer(cs))
	return C.st_new_jstring(env, cs)
}

//export Java_info_loveyu_mfca_plugin_SyncthingPluginCore_nativeStart
func Java_info_loveyu_mfca_plugin_SyncthingPluginCore_nativeStart(env *C.JNIEnv, obj C.jobject, jConfigJSON C.jstring) C.jint {
	_ = obj
	cStr := C.st_get_jstring(env, jConfigJSON)
	if cStr == nil {
		return -1
	}
	rawJSON := C.GoString(cStr)
	C.st_release_jstring(env, jConfigJSON, cStr)

	if err := globalRunner.StartFromJSON(rawJSON); err != nil {
		return -2
	}
	return 0
}

//export Java_info_loveyu_mfca_plugin_SyncthingPluginCore_nativeStop
func Java_info_loveyu_mfca_plugin_SyncthingPluginCore_nativeStop(env *C.JNIEnv, obj C.jobject) {
	_ = env
	_ = obj
	globalRunner.Stop()
}

//export Java_info_loveyu_mfca_plugin_SyncthingPluginCore_nativeIsRunning
func Java_info_loveyu_mfca_plugin_SyncthingPluginCore_nativeIsRunning(env *C.JNIEnv, obj C.jobject) C.jboolean {
	_ = env
	_ = obj
	if globalRunner.IsRunning() {
		return C.JNI_TRUE
	}
	return C.JNI_FALSE
}

//export Java_info_loveyu_mfca_plugin_SyncthingPluginCore_nativeGetDeviceId
func Java_info_loveyu_mfca_plugin_SyncthingPluginCore_nativeGetDeviceId(env *C.JNIEnv, obj C.jobject) C.jstring {
	_ = obj
	cs := C.CString(globalRunner.GetDeviceID())
	defer C.free(unsafe.Pointer(cs))
	return C.st_new_jstring(env, cs)
}

//export Java_info_loveyu_mfca_plugin_SyncthingPluginCore_nativeGetLastError
func Java_info_loveyu_mfca_plugin_SyncthingPluginCore_nativeGetLastError(env *C.JNIEnv, obj C.jobject) C.jstring {
	_ = obj
	cs := C.CString(globalRunner.GetLastError())
	defer C.free(unsafe.Pointer(cs))
	return C.st_new_jstring(env, cs)
}

func main() {}
