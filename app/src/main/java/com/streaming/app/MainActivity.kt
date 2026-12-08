package com.streaming.app

import android.Manifest
import android.content.Intent
import android.content.pm.PackageManager
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.os.PowerManager
import android.provider.Settings
import android.util.Log
import android.webkit.JavascriptInterface
import android.webkit.ValueCallback
import android.webkit.WebChromeClient
import android.webkit.WebView
import android.webkit.WebViewClient
import androidx.activity.result.contract.ActivityResultContracts
import androidx.appcompat.app.AppCompatActivity
import androidx.core.content.ContextCompat
import com.streaming.app.databinding.ActivityMainBinding
import com.streaming.app.service.StreamingForegroundService
import org.json.JSONObject
import java.net.HttpURLConnection
import java.net.URL

class MainActivity : AppCompatActivity() {

    private lateinit var binding: ActivityMainBinding
    private var fileChooserCallback: ValueCallback<Array<Uri>>? = null
    private var pendingExportContent: String? = null

    private val notificationPermissionLauncher = registerForActivityResult(
        ActivityResultContracts.RequestPermission(),
    ) { }

    private val openDocumentLauncher = registerForActivityResult(
        ActivityResultContracts.OpenDocument(),
    ) { uri ->
        val callback = fileChooserCallback
        fileChooserCallback = null
        callback?.onReceiveValue(if (uri != null) arrayOf(uri) else null)
    }

    private val createDocumentLauncher = registerForActivityResult(
        ActivityResultContracts.CreateDocument("application/x-yaml"),
    ) { uri ->
        val content = pendingExportContent
        pendingExportContent = null
        if (uri == null || content == null) {
            notifyExportResult(false, "Export cancelled.")
            return@registerForActivityResult
        }
        Thread({
            try {
                contentResolver.openOutputStream(uri)?.use { stream ->
                    stream.write(content.toByteArray(Charsets.UTF_8))
                } ?: throw IllegalStateException("Could not open selected file")
                notifyExportResult(true, "Configuration exported.")
            } catch (error: Exception) {
                Log.e(TAG, "Failed to write exported configuration", error)
                notifyExportResult(false, error.message ?: "Could not save configuration.")
            }
        }, "config-export").start()
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        binding = ActivityMainBinding.inflate(layoutInflater)
        setContentView(binding.root)

        binding.configWebView.apply {
            settings.javaScriptEnabled = true
            settings.domStorageEnabled = true
            webViewClient = WebViewClient()
            webChromeClient = object : WebChromeClient() {
                override fun onShowFileChooser(
                    webView: WebView?,
                    filePathCallback: ValueCallback<Array<Uri>>?,
                    fileChooserParams: FileChooserParams?,
                ): Boolean {
                    fileChooserCallback?.onReceiveValue(null)
                    fileChooserCallback = filePathCallback
                    return try {
                        openDocumentLauncher.launch(arrayOf("*/*"))
                        true
                    } catch (error: Exception) {
                        Log.e(TAG, "Could not open file chooser", error)
                        fileChooserCallback = null
                        false
                    }
                }
            }
            addJavascriptInterface(BackupBridge(), "AndroidBackup")
        }

        StreamingForegroundService.start(this)
        requestNotificationPermissionIfNeeded()
        requestBatteryExemptionIfNeeded()
        waitForServerAndLoadConfiguration()
    }

    override fun onBackPressed() {
        if (binding.configWebView.canGoBack()) {
            binding.configWebView.goBack()
        } else {
            super.onBackPressed()
        }
    }

    private fun requestNotificationPermissionIfNeeded() {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
            val granted = ContextCompat.checkSelfPermission(
                this,
                Manifest.permission.POST_NOTIFICATIONS,
            ) == PackageManager.PERMISSION_GRANTED
            if (!granted) {
                notificationPermissionLauncher.launch(Manifest.permission.POST_NOTIFICATIONS)
            }
        }
    }

    /**
     * An exempt app is allowed to start its foreground service from the
     * background, which is what the watchdog relies on after Android kills
     * the server. Asked once per install so a decline is not nagged at.
     */
    private fun requestBatteryExemptionIfNeeded() {
        val power = getSystemService(PowerManager::class.java) ?: return
        if (power.isIgnoringBatteryOptimizations(packageName)) {
            return
        }

        val prefs = getSharedPreferences(SETUP_PREFS, MODE_PRIVATE)
        if (prefs.getBoolean(KEY_BATTERY_PROMPT_SHOWN, false)) {
            return
        }
        prefs.edit().putBoolean(KEY_BATTERY_PROMPT_SHOWN, true).apply()

        val intent = Intent(
            Settings.ACTION_REQUEST_IGNORE_BATTERY_OPTIMIZATIONS,
            Uri.parse("package:$packageName"),
        )
        try {
            startActivity(intent)
        } catch (error: Exception) {
            Log.w(TAG, "This device has no battery optimization dialog", error)
        }
    }

    private fun waitForServerAndLoadConfiguration() {
        Thread({
            val bootstrap = (application as StreamingApplication).serverBootstrap
            var port = bootstrap.currentHttpPort()
            repeat(SERVER_READY_ATTEMPTS) {
                port = bootstrap.currentHttpPort(port)
                if (serverIsReady(port)) {
                    runOnUiThread { loadConfigurationPage(port) }
                    return@Thread
                }
                try {
                    Thread.sleep(SERVER_READY_RETRY_MS)
                } catch (_: InterruptedException) {
                    return@Thread
                }
            }
            runOnUiThread { loadConfigurationPage(bootstrap.currentHttpPort(port)) }
        }, "server-ready").start()
    }

    private fun serverIsReady(port: Int): Boolean {
        return try {
            val connection = URL("http://127.0.0.1:$port/api/status")
                .openConnection() as HttpURLConnection
            connection.connectTimeout = SERVER_READY_TIMEOUT_MS
            connection.readTimeout = SERVER_READY_TIMEOUT_MS
            connection.useCaches = false
            try {
                connection.responseCode == HttpURLConnection.HTTP_OK
            } finally {
                connection.disconnect()
            }
        } catch (_: Exception) {
            false
        }
    }

    private fun loadConfigurationPage(port: Int) {
        binding.configWebView.loadUrl("http://127.0.0.1:$port/config")
    }

    private fun notifyExportResult(ok: Boolean, message: String) {
        val quoted = JSONObject.quote(message)
        runOnUiThread {
            binding.configWebView.evaluateJavascript(
                "window.__onBackupExportResult && window.__onBackupExportResult($ok, $quoted);",
                null,
            )
        }
    }

    private inner class BackupBridge {
        @JavascriptInterface
        fun exportConfig(filename: String, content: String) {
            val safeName = filename.ifBlank { "streaming-config.yaml" }
            runOnUiThread {
                pendingExportContent = content
                try {
                    createDocumentLauncher.launch(safeName)
                } catch (error: Exception) {
                    Log.e(TAG, "Could not open save dialog", error)
                    pendingExportContent = null
                    notifyExportResult(false, "Could not open file explorer.")
                }
            }
        }
    }

    companion object {
        private const val TAG = "StreamingMainActivity"
        private const val SETUP_PREFS = "streaming_setup"
        private const val KEY_BATTERY_PROMPT_SHOWN = "battery_prompt_shown"
        private const val SERVER_READY_ATTEMPTS = 30
        private const val SERVER_READY_RETRY_MS = 500L
        private const val SERVER_READY_TIMEOUT_MS = 400
    }
}
