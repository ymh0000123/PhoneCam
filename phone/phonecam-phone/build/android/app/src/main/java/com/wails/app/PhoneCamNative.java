package com.wails.app;

import android.app.Activity;
import android.view.Window;
import android.view.WindowManager;
import android.webkit.JavascriptInterface;

/**
 * 暴露给网页的一小组手机原生能力，网页里通过 window.phonecamNative 调用。
 */
public class PhoneCamNative {
    private final Activity activity;

    public PhoneCamNative(Activity activity) {
        this.activity = activity;
    }

    /**
     * 打开或关闭“保持屏幕常亮”，免得息屏后系统停掉摄像头。
     * 只加/清窗口常亮标记，不改窗口亮度，亮度仍由系统设置决定。
     */
    @JavascriptInterface
    public void setScreenAwake(final boolean on) {
        activity.runOnUiThread(() -> {
            Window window = activity.getWindow();
            if (window == null) return;
            if (on) {
                window.addFlags(WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON);
            } else {
                window.clearFlags(WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON);
            }
        });
    }
}
