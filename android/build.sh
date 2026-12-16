#!/bin/sh
# Builds the Android app, android/build/tps.apk: the dashboard built for
# android/arm64 as libtps.so (whose web bundle, web/dist, must be built
# first: npm run build), in the WebView of src/. It takes Go, a JDK, zip and,
# in $ANDROID_HOME, the build-tools and platform named below. The release
# workflow signs it with the keystore in $ANDROID_KEYSTORE (its password in
# $ANDROID_KEYSTORE_PASSWORD); without one, a throwaway key made here does,
# which is fine for trying a build but cannot update an install signed with
# another.
set -eu
cd "$(dirname "$0")"
tools=$ANDROID_HOME/build-tools/36.1.0
jar=$ANDROID_HOME/platforms/android-36/android.jar
version=$(python3 -c 'import json; print(json.load(open("../package.json"))["version"])')
out=build

rm -rf $out
mkdir -p $out/res/mipmap-xxxhdpi $out/apk/lib/arm64-v8a $out/classes
cp ../web/icon-192.png $out/res/mipmap-xxxhdpi/ic_launcher.png
(cd .. && GOOS=android GOARCH=arm64 CGO_ENABLED=0 go build -trimpath \
	-ldflags="-s -w -X github.com/vanviegen/tps/ui.Version=v$version" -o android/$out/apk/lib/arm64-v8a/libtps.so .)

"$tools/aapt2" compile --dir $out/res -o $out/res.zip
"$tools/aapt2" link -I "$jar" --manifest AndroidManifest.xml -o $out/unsigned.apk $out/res.zip \
	--min-sdk-version 26 --target-sdk-version 34 \
	--version-name "$version" --version-code "$(echo "$version" | awk -F. '{ print $1 * 10000 + $2 * 100 + $3 }')"
javac -Xlint:-options --release 11 -classpath "$jar" -d $out/classes $(find src -name '*.java')
"$tools/d8" --release --min-api 26 --lib "$jar" --output $out/apk $(find $out/classes -name '*.class')
(cd $out/apk && zip -qr ../unsigned.apk .)
"$tools/zipalign" -p -f 4 $out/unsigned.apk $out/aligned.apk

if [ -z "${ANDROID_KEYSTORE:-}" ]; then
	ANDROID_KEYSTORE=$out/throwaway.jks ANDROID_KEYSTORE_PASSWORD=throwaway
	keytool -genkeypair -keystore $ANDROID_KEYSTORE -storepass $ANDROID_KEYSTORE_PASSWORD -alias tps \
		-keyalg RSA -keysize 2048 -validity 10000 -dname CN=TPS >/dev/null 2>&1
	export ANDROID_KEYSTORE_PASSWORD
fi
"$tools/apksigner" sign --ks "$ANDROID_KEYSTORE" --ks-pass env:ANDROID_KEYSTORE_PASSWORD --out $out/tps.apk $out/aligned.apk
echo "Built android/$out/tps.apk"
