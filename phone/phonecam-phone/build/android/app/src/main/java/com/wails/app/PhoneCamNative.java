package com.wails.app;

import android.app.Activity;
import android.view.Window;
import android.view.WindowManager;
import android.webkit.JavascriptInterface;

/**
 * 暴露给网页的一小组手机原生能力，网页里通过 window.phonecamNative 调用。
 */
public class PhoneCamNative {
    // 推流时把屏幕调到最暗但不熄灭，免得息屏后系统停掉摄像头。
    private static final float DIM_BRIGHTNESS = 0.01f;

    private final Activity activity;

    public PhoneCamNative(Activity activity) {
        this.activity = activity;
    }

    /**
     * 打开或关闭“保持屏幕常亮并调到最暗”。
     * 只改当前窗口的亮度，不需要额外权限；关闭时恢复系统原本的亮度设置。
     */
    @JavascriptInterface
    public void setScreenAwake(final boolean on) {
        activity.runOnUiThread(() -> {
            Window window = activity.getWindow();
            if (window == null) return;
            WindowManager.LayoutParams lp = window.getAttributes();
            if (on) {
                window.addFlags(WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON);
                lp.screenBrightness = DIM_BRIGHTNESS;
            } else {
                window.clearFlags(WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON);
                lp.screenBrightness = WindowManager.LayoutParams.BRIGHTNESS_OVERRIDE_NONE;
            }
            window.setAttributes(lp);
        });
    }
}
