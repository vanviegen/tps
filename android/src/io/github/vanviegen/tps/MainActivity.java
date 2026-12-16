package io.github.vanviegen.tps;

import android.Manifest;
import android.app.Activity;
import android.content.ActivityNotFoundException;
import android.content.Intent;
import android.content.pm.PackageManager;
import android.net.ConnectivityManager;
import android.net.LinkProperties;
import android.net.Network;
import android.net.Uri;
import android.os.Bundle;
import android.webkit.PermissionRequest;
import android.webkit.ValueCallback;
import android.webkit.WebChromeClient;
import android.webkit.WebResourceError;
import android.webkit.WebResourceRequest;
import android.webkit.WebView;
import android.webkit.WebViewClient;
import java.io.File;
import java.io.IOException;
import java.io.UncheckedIOException;
import java.net.InetAddress;
import java.nio.file.Files;
import java.util.Map;

/**
 * TPS on a phone: the dashboard — the Go binary, shipped as libtps.so — runs
 * on the phone's loopback, shown in a WebView, and reaches hosts over SSH as
 * on a desktop, with an ssh of its own (see sshx.Builtin). Links to anywhere
 * else, a service's forwarded port among them, open in the browser.
 */
public class MainActivity extends Activity {
	private static final int PORT = 4820;
	private static final String URL = "http://127.0.0.1:" + PORT + "/";
	private static final int PICK_FILES = 1, MIC = 2;

	/** The dashboard: it outlives the activity, for as long as the app's process lives. */
	private static Process server;

	private WebView web;
	private ValueCallback<Uri[]> picked;
	private PermissionRequest micRequest;

	@Override
	protected void onCreate(Bundle state) {
		super.onCreate(state);
		startServer();
		web = new WebView(this);
		web.getSettings().setJavaScriptEnabled(true);
		web.getSettings().setDomStorageEnabled(true);
		web.setWebViewClient(new WebViewClient() {
			@Override
			public boolean shouldOverrideUrlLoading(WebView view, WebResourceRequest req) {
				if (req.getUrl().toString().startsWith(URL)) return false;
				try {
					startActivity(new Intent(Intent.ACTION_VIEW, req.getUrl()));
				} catch (ActivityNotFoundException e) {
					// nothing on the phone opens it
				}
				return true;
			}

			// The dashboard takes a moment to come up, and comes up again
			// when it was gone: until it answers, keep trying.
			@Override
			public void onReceivedError(WebView view, WebResourceRequest req, WebResourceError err) {
				if (!req.isForMainFrame()) return;
				startServer();
				view.postDelayed(view::reload, 500);
			}
		});
		web.setWebChromeClient(new WebChromeClient() {
			// The chat's paperclip.
			@Override
			public boolean onShowFileChooser(WebView view, ValueCallback<Uri[]> callback, FileChooserParams params) {
				picked = callback;
				try {
					startActivityForResult(params.createIntent(), PICK_FILES);
				} catch (ActivityNotFoundException e) {
					picked = null;
					return false;
				}
				return true;
			}

			// The chat's microphone, which needs the app's permission first.
			@Override
			public void onPermissionRequest(PermissionRequest req) {
				if (checkSelfPermission(Manifest.permission.RECORD_AUDIO) == PackageManager.PERMISSION_GRANTED) {
					req.grant(req.getResources());
				} else {
					micRequest = req;
					requestPermissions(new String[] { Manifest.permission.RECORD_AUDIO }, MIC);
				}
			}
		});
		setContentView(web);
		web.loadUrl(URL);
	}

	@Override
	protected void onActivityResult(int request, int result, Intent data) {
		if (request == PICK_FILES && picked != null) {
			picked.onReceiveValue(WebChromeClient.FileChooserParams.parseResult(result, data));
			picked = null;
		}
	}

	@Override
	public void onRequestPermissionsResult(int request, String[] permissions, int[] results) {
		if (request == MIC && micRequest != null) {
			if (results.length > 0 && results[0] == PackageManager.PERMISSION_GRANTED) micRequest.grant(micRequest.getResources());
			else micRequest.deny();
			micRequest = null;
		}
	}

	@Override
	@SuppressWarnings("deprecation")
	public void onBackPressed() {
		if (web.canGoBack()) web.goBack();
		else super.onBackPressed();
	}

	/** Start the dashboard, unless it is running: in the app's own files, as its home. */
	private void startServer() {
		if (server != null && server.isAlive()) return;
		File dns = new File(getFilesDir(), "dns");
		if (server == null) watchDns(dns);
		ProcessBuilder pb = new ProcessBuilder(getApplicationInfo().nativeLibraryDir + "/libtps.so", "--port", String.valueOf(PORT), "--no-open");
		Map<String, String> env = pb.environment();
		env.put("HOME", getFilesDir().getPath());
		env.put("TMPDIR", getCacheDir().getPath());
		env.put("TPS_DNS", dns.getPath());
		pb.redirectErrorStream(true).redirectOutput(new File(getFilesDir(), "tps.log"));
		try {
			server = pb.start();
		} catch (IOException e) {
			throw new UncheckedIOException(e);
		}
	}

	/**
	 * Keep the DNS servers of the network the phone uses in dns, from now on:
	 * the dashboard has no other way to learn them (see main_android.go).
	 */
	private void watchDns(File dns) {
		ConnectivityManager cm = getSystemService(ConnectivityManager.class);
		writeDns(dns, cm.getLinkProperties(cm.getActiveNetwork()));
		cm.registerDefaultNetworkCallback(new ConnectivityManager.NetworkCallback() {
			@Override
			public void onLinkPropertiesChanged(Network network, LinkProperties props) {
				writeDns(dns, props);
			}
		});
	}

	private static void writeDns(File dns, LinkProperties props) {
		StringBuilder servers = new StringBuilder();
		if (props != null) {
			for (InetAddress a : props.getDnsServers()) servers.append(a.getHostAddress()).append('\n');
		}
		try {
			Files.write(dns.toPath(), servers.toString().getBytes());
		} catch (IOException e) {
			throw new UncheckedIOException(e);
		}
	}
}
