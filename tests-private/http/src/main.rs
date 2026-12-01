use super::*;

#[test]
fn a_new_showing_of_the_same_list_is_not_picked_again_at_once() {
    let base = "skin:source_results.xml";
    assert_eq!(prompt_showing_base("skin:source_results.xml-6"), base);
    assert_eq!(prompt_showing_base("w12000-3"), "w12000");
    assert_eq!(prompt_showing_base("plain"), "plain");
    assert!(hold_source_pick(
        base,
        "skin:source_results.xml-7",
        false,
        Duration::from_secs(1)
    ));
    assert!(!hold_source_pick(
        base,
        "skin:source_results.xml-7",
        false,
        SOURCE_PICK_RETRY
    ));
    // The list went away and came back: that copy did not play.
    assert!(!hold_source_pick(
        base,
        "skin:source_results.xml-8",
        true,
        Duration::from_secs(1)
    ));
    assert!(!hold_source_pick(
        "",
        "skin:source_results.xml-1",
        true,
        Duration::ZERO
    ));
    assert!(!hold_source_pick(
        base,
        "skin:other.xml-1",
        false,
        Duration::from_secs(1)
    ));
    assert!(!source_pick_waits(
        "Kodi's list is not ready yet. Try again, or cancel."
    ));
    assert!(source_pick_waits("That prompt is gone."));
}

#[test]
fn a_picked_row_counts_only_after_its_list_goes_away() {
    let mut attempts = SourceAttempts::new();
    attempts.note_list_left();
    assert!(attempts.tried.is_empty());
    attempts.base = "skin:source_results.xml".into();
    attempts.pending = Some("Movie.1080p".into());
    attempts.list_left = false;
    attempts.note_list_left();
    assert_eq!(attempts.tried, vec!["Movie.1080p".to_string()]);
    assert!(attempts.pending.is_none());
    attempts.note_list_left();
    assert_eq!(attempts.tried.len(), 1);
}

#[test]
fn the_same_list_is_left_to_the_viewer_after_answers_keep_failing() {
    let mut attempts = SourceAttempts::new();
    let start = Instant::now();
    let base = "skin:source_results.xml";
    attempts.note_failure(base, start);
    assert!(!attempts.failures_expired(start));
    assert!(!attempts.failures_expired(start + SOURCE_PICK_RETRY - Duration::from_millis(1)));
    assert!(attempts.failures_expired(start + SOURCE_PICK_RETRY));
    // The same list keeps the original clock. A flicker away does not reset it.
    attempts.note_failure(base, start + Duration::from_secs(3));
    assert!(attempts.failures_expired(start + SOURCE_PICK_RETRY));
    attempts.note_list_left();
    assert!(attempts.failures_expired(start + SOURCE_PICK_RETRY));
    // A different list starts again.
    attempts.note_failure("skin:other.xml", start + SOURCE_PICK_RETRY);
    assert!(!attempts.failures_expired(start + SOURCE_PICK_RETRY));
    assert!(attempts.failures_expired(start + SOURCE_PICK_RETRY + SOURCE_PICK_RETRY));
    attempts.clear_failure();
    assert!(!attempts.failures_expired(start + SOURCE_PICK_RETRY * 3));
}

#[test]
fn plugin_urls_come_out_of_addon_actions() {
    assert_eq!(
        plugin_target("RunPlugin(plugin://plugin.video.example/?mode=1)"),
        Some("plugin://plugin.video.example/?mode=1".to_string())
    );
    assert_eq!(
        plugin_target("ActivateWindow(10025,\"plugin://plugin.video.example/\",return)"),
        Some("plugin://plugin.video.example/".to_string())
    );
    assert_eq!(plugin_target("Nothing"), None);
}

#[test]
fn a_foreign_restart_is_a_conflict() {
    let (code, body) = from_engine(EngineError::ForeignRestart);
    assert_eq!(code, StatusCode::CONFLICT);
    let text = body.0.detail.as_str();
    assert!(text.contains("already running"));
    assert!(!text.to_ascii_lowercase().contains("password"));
}

#[test]
fn not_found_uses_a_public_sentence() {
    let (code, body) = from_engine(EngineError::NotFound);
    assert_eq!(code, StatusCode::NOT_FOUND);
    assert_eq!(body.0.detail, "That item is gone.");
}

#[test]
fn bad_request_keeps_the_engine_sentence() {
    let (code, body) = from_engine(EngineError::BadRequest(
        "That item is an add-on action, not a video.".into(),
    ));
    assert_eq!(code, StatusCode::BAD_REQUEST);
    assert_eq!(
        body.0.detail,
        "That item is an add-on action, not a video."
    );
    let (code, body) = from_engine(EngineError::BadRequest("Enter a name.".into()));
    assert_eq!(code, StatusCode::BAD_REQUEST);
    assert_eq!(body.0.detail, "Enter a name.");
}

#[test]
fn list_put_name_rejects_blank_and_keeps_omitted() {
    assert_eq!(list_put_name(None).unwrap(), "");
    assert_eq!(list_put_name(Some("  Show  ")).unwrap(), "Show");
    let err = list_put_name(Some("   ")).unwrap_err();
    assert_eq!(err.0, StatusCode::BAD_REQUEST);
    assert_eq!(err.1 .0.detail, "Enter a name.");
    let err = list_put_name(Some("")).unwrap_err();
    assert_eq!(err.1 .0.detail, "Enter a name.");
}

#[test]
fn saved_answers_for_every_id_played_or_not() {
    let path = std::env::temp_dir().join(format!("portal-http-saved-{}.json", std::process::id()));
    let _ = std::fs::remove_file(&path);
    let mut store = Store::open(&path).unwrap();
    let movie = "plugin://plugin.video.example/?action=play&title=Example&year=1994";
    let show = "plugin://plugin.video.example/?action=seasons&id=7";
    store
        .put_watchlist_with(
            movie,
            TitleKind::Movie,
            "Example",
            None,
            TitleFacts::new(Some(1994), Some("tt0111161")),
        )
        .unwrap();
    store
        .put_bookmark(show, TitleKind::Tv, "Show", None)
        .unwrap();
    let ids = vec![
        movie.to_string(),
        show.to_string(),
        "plugin://plugin.video.example/?other".to_string(),
        "  ".to_string(),
    ];
    let map = saved_map(&store, &ids);
    let json = serde_json::to_value(&map).unwrap();
    assert_eq!(
        json,
        json!({"items": {
            movie: {"watchlist": true, "bookmarks": false},
            show: {"watchlist": false, "bookmarks": true},
            "plugin://plugin.video.example/?other": {"watchlist": false, "bookmarks": false}
        }})
    );
    assert_eq!(
        store.title(movie).unwrap().imdb_id.as_deref(),
        Some("tt0111161")
    );
    let _ = std::fs::remove_file(&path);
}

#[test]
fn play_refusal_matches_http_play_guard() {
    assert_eq!(
        play_refusal(
            "plugin://plugin.video.example/?action=rd_Authorize",
            "Authorize"
        ),
        Some("That item is an add-on action, not a video.")
    );
    assert_eq!(
        play_refusal("plugin://plugin.video.example/?action=tools", "Tools"),
        Some("That item is an add-on action, not a video.")
    );
}

#[test]
fn media_names_pick_a_content_type() {
    assert!(media_type("index.m3u8").contains("mpegurl"));
    assert!(media_type("sub00001.vtt").contains("vtt"));
    assert_eq!(media_type("seg00001.ts"), "video/mp2t");
    assert_eq!(media_type("cast.mp4"), "video/mp4");
    assert_eq!(media_type("movie.m4v"), "video/mp4");
}

#[test]
fn byte_ranges_seek_instead_of_reading_the_file() {
    assert_eq!(
        media_span(None, 1_500_000_000),
        MediaSpan::Full { len: 1_500_000_000 }
    );
    assert_eq!(
        media_span(Some("bytes=0-1048575"), 1_500_000_000),
        MediaSpan::Partial {
            start: 0,
            end: 1_048_575,
            total: 1_500_000_000
        }
    );
    assert_eq!(
        media_span(Some("bytes=4-"), 10),
        MediaSpan::Partial {
            start: 4,
            end: 9,
            total: 10
        }
    );
    assert_eq!(
        media_span(Some("bytes=-2"), 10),
        MediaSpan::Partial {
            start: 8,
            end: 9,
            total: 10
        }
    );
    assert_eq!(
        media_span(Some("bytes=0-1,2-3"), 10),
        MediaSpan::Partial {
            start: 0,
            end: 1,
            total: 10
        }
    );
    assert_eq!(
        media_span(Some("bytes=10-"), 10),
        MediaSpan::Unsatisfiable { total: 10 }
    );
    assert_eq!(
        media_span(Some("items=0-1"), 10),
        MediaSpan::Full { len: 10 }
    );
    assert_eq!(
        media_span(Some("bytes=-0"), 10),
        MediaSpan::Unsatisfiable { total: 10 }
    );
}

#[test]
fn media_responses_allow_any_origin_and_partial_content() {
    let partial = media_response(
        "video/mp4",
        MediaSpan::Partial {
            start: 0,
            end: 3,
            total: 10,
        },
        Body::empty(),
    );
    assert_eq!(partial.status(), StatusCode::PARTIAL_CONTENT);
    let headers = partial.headers();
    assert_eq!(
        headers.get(header::ACCESS_CONTROL_ALLOW_ORIGIN).unwrap(),
        "*"
    );
    assert_eq!(headers.get(header::CONTENT_RANGE).unwrap(), "bytes 0-3/10");
    assert_eq!(headers.get(header::CONTENT_LENGTH).unwrap(), "4");
    assert_eq!(headers.get(header::CONTENT_TYPE).unwrap(), "video/mp4");
    assert_eq!(headers.get(header::ACCEPT_RANGES).unwrap(), "bytes");

    let full = media_response("video/mp2t", MediaSpan::Full { len: 10 }, Body::empty());
    assert_eq!(full.status(), StatusCode::OK);
    assert!(full.headers().get(header::CONTENT_RANGE).is_none());
    assert_eq!(full.headers().get(header::CONTENT_LENGTH).unwrap(), "10");

    let bad = media_response(
        "video/mp4",
        MediaSpan::Unsatisfiable { total: 10 },
        Body::empty(),
    );
    assert_eq!(bad.status(), StatusCode::RANGE_NOT_SATISFIABLE);
    assert_eq!(
        bad.headers().get(header::CONTENT_RANGE).unwrap(),
        "bytes */10"
    );
}

#[test]
fn a_settings_window_kodi_opened_names_its_add_on() {
    let dir = std::env::temp_dir().join(format!(
        "portal-opened-settings-{}-{:?}",
        std::process::id(),
        std::thread::current().id()
    ));
    let _ = std::fs::remove_dir_all(&dir);
    for (id, name) in [("plugin.video.one", "One - Two"), ("script.other", "Other")] {
        let addon = dir.join("addons").join(id);
        std::fs::create_dir_all(addon.join("resources")).unwrap();
        std::fs::write(
            addon.join("addon.xml"),
            format!(r#"<addon id="{id}" name="{name}" version="1.0.0"></addon>"#),
        )
        .unwrap();
        std::fs::write(addon.join("resources").join("settings.xml"), "<settings/>").unwrap();
    }
    let settings = Settings::new(dir.clone(), dir.join("none"));
    // Kodi's word for "Settings" changes with its language; the name does not.
    assert_eq!(
        opened_settings_addon(&settings, "Settings - Other").as_deref(),
        Some("script.other")
    );
    assert_eq!(
        opened_settings_addon(&settings, "Einstellungen - One - Two").as_deref(),
        Some("plugin.video.one")
    );
    // A heading that names nothing belongs to the add-on just run.
    *LAST_RUN.lock().unwrap() = None;
    assert_eq!(opened_settings_addon(&settings, "Settings - Missing"), None);
    note_run("script.other");
    assert_eq!(
        opened_settings_addon(&settings, "").as_deref(),
        Some("script.other")
    );
    note_run("not.installed");
    assert_eq!(opened_settings_addon(&settings, ""), None);
    *LAST_RUN.lock().unwrap() = None;
    assert_eq!(
        plugin_addon("RunPlugin(plugin://plugin.video.one/?action=x)").as_deref(),
        Some("plugin.video.one")
    );
    assert_eq!(plugin_addon("plugin://"), None);
    assert_eq!(plugin_addon("special://home"), None);
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn the_release_package_switches_the_default_and_keeps_the_legacy_bundle() {
    async fn url(app: Router) -> String {
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let base = format!("http://{}", listener.local_addr().unwrap());
        tokio::spawn(async move { axum::serve(listener, app).await.ok() });
        base
    }
    let dir = std::env::temp_dir().join(format!("portal-dashboards-{}", std::process::id()));
    let legacy = dir.join("web");
    let next = dir.join("web-next");
    std::fs::create_dir_all(legacy.join("assets")).unwrap();
    std::fs::create_dir_all(&next).unwrap();
    std::fs::write(legacy.join("index.html"), "<p>legacy</p>").unwrap();
    std::fs::write(legacy.join("assets/old.js"), "/* old */").unwrap();
    let client = reqwest::Client::builder().redirect(reqwest::redirect::Policy::none()).build().unwrap();
    let request = |base: &str, path: &str| client.get(format!("{base}{path}")).send();

    let legacy_only = url(serve_dashboards(Router::new(), &legacy, &next)).await;
    assert_eq!(request(&legacy_only, "/").await.unwrap().text().await.unwrap(), "<p>legacy</p>");
    assert_eq!(request(&legacy_only, "/next/").await.unwrap().status(), StatusCode::NOT_FOUND);

    std::fs::write(next.join("index.html"), "<p>next</p>").unwrap();
    std::fs::write(next.join("app_bg.wasm"), b"\0asm\x01\0\0\0").unwrap();
    let preview = url(serve_dashboards(Router::new(), &legacy, &next)).await;
    assert_eq!(request(&preview, "/").await.unwrap().text().await.unwrap(), "<p>legacy</p>");
    assert_eq!(request(&preview, "/next/").await.unwrap().text().await.unwrap(), "<p>next</p>");

    std::fs::write(next.join("remedy-webgl-worker.js"), "/* worker */").unwrap();
    let old_release = url(serve_dashboards(Router::new(), &legacy, &next)).await;
    assert!(request(&old_release, "/").await.unwrap().text().await.unwrap().contains("WebAssembly.validate"));
    std::fs::remove_file(next.join("remedy-webgl-worker.js")).unwrap();
    std::fs::write(next.join("portal-dashboard.release"), "Portal").unwrap();
    let api = Router::new().route("/vendor/hls.min.js", get(|| async { "hls fixture" }));
    let release = url(serve_dashboards(api, &legacy, &next)).await;
    let selector = request(&release, "/").await.unwrap();
    assert_eq!(selector.headers()[header::CONTENT_TYPE], "text/html; charset=utf-8");
    let selector = selector.text().await.unwrap();
    assert!(selector.contains("WebAssembly.validate"));
    let dashboard = concat!("/dashboard/", env!("CARGO_PKG_VERSION"), "/");
    assert!(selector.contains("/legacy/") && selector.contains(dashboard));
    assert_eq!(request(&release, dashboard).await.unwrap().text().await.unwrap(), "<p>next</p>");
    let current_wasm = concat!("/dashboard/", env!("CARGO_PKG_VERSION"), "/app_bg.wasm");
    assert_eq!(request(&release, current_wasm).await.unwrap().status(), StatusCode::OK);
    // An earlier version's address, kept by a tab open across the update: its page and
    // files go to `/`, and its cache-first worker is replaced by one that retires itself.
    for earlier in ["/dashboard/1.0.10", "/dashboard/1.0.10/", "/dashboard/1.0.10/app_bg.wasm"] {
        let sent = request(&release, earlier).await.unwrap();
        assert!(sent.status().is_redirection(), "{earlier}: {}", sent.status());
        assert_eq!(sent.headers()[header::LOCATION], "/", "{earlier}");
        assert_eq!(sent.headers()[header::CACHE_CONTROL], "no-store", "{earlier}");
    }
    let retired = request(&release, "/dashboard/1.0.10/sw.js").await.unwrap();
    assert_eq!(retired.status(), StatusCode::OK);
    assert!(retired.headers()[header::CONTENT_TYPE].to_str().unwrap().starts_with("text/javascript"));
    assert_eq!(retired.headers()[header::CACHE_CONTROL], "no-store");
    let retired = retired.text().await.unwrap();
    assert!(retired.contains("skipWaiting") && retired.contains("unregister") && retired.contains("navigate('/')"));
    assert_eq!(request(&release, "/legacy/").await.unwrap().text().await.unwrap(), "<p>legacy</p>");
    let old_moved = request(&release, "/legacy").await.unwrap();
    assert_eq!(old_moved.status(), StatusCode::PERMANENT_REDIRECT);
    assert_eq!(old_moved.headers()[header::LOCATION], "/legacy/");
    assert_eq!(request(&release, "/assets/old.js").await.unwrap().text().await.unwrap(), "/* old */");
    assert_eq!(request(&release, "/vendor/hls.min.js").await.unwrap().text().await.unwrap(), "hls fixture");
    assert_eq!(request(&release, "/next/").await.unwrap().text().await.unwrap(), "<p>next</p>");
    let moved = request(&release, "/next").await.unwrap();
    assert_eq!(moved.status(), StatusCode::PERMANENT_REDIRECT);
    assert_eq!(moved.headers()[header::LOCATION], "/next/");
    let wasm = request(&release, "/next/app_bg.wasm").await.unwrap();
    assert_eq!(wasm.headers()[header::CONTENT_TYPE], "application/wasm");
    let _ = std::fs::remove_dir_all(&dir);
}

#[test]
fn wasm_is_compressed() {
    let mut headers = HeaderMap::new();
    headers.insert(header::CONTENT_TYPE, HeaderValue::from_static("application/wasm"));
    let none = axum::http::Extensions::new();
    assert!(compressible(StatusCode::OK, axum::http::Version::HTTP_11, &headers, &none));
    headers.insert(header::CONTENT_TYPE, HeaderValue::from_static("video/mp2t"));
    assert!(!compressible(StatusCode::OK, axum::http::Version::HTTP_11, &headers, &none));
}

#[test]
fn request_trace_leaves_pairing_tickets_out() {
    #[derive(Clone, Default)]
    struct Capture(Arc<Mutex<Vec<u8>>>);
    impl std::io::Write for Capture {
        fn write(&mut self, bytes: &[u8]) -> std::io::Result<usize> {
            self.0.lock().unwrap().extend_from_slice(bytes);
            Ok(bytes.len())
        }
        fn flush(&mut self) -> std::io::Result<()> {
            Ok(())
        }
    }
    let capture = Capture::default();
    let read = capture.clone();
    let subscriber = tracing_subscriber::fmt()
        .with_max_level(tracing::Level::DEBUG)
        .with_writer(move || capture.clone())
        .with_ansi(false)
        .finish();
    let request = axum::http::Request::builder()
        .uri("/api/pair/status?ticket=fixture-secret")
        .body(Body::empty())
        .unwrap();
    tracing::subscriber::with_default(subscriber, || {
        request_span(&request).in_scope(|| tracing::debug!("served"));
    });
    let log = read.0.lock().unwrap();
    let log = std::str::from_utf8(&log).unwrap();
    assert!(log.contains("/api/pair/status"));
    assert!(!log.contains("ticket") && !log.contains("fixture-secret"));
}

#[tokio::test]
async fn localhost_also_listens_on_ipv6_loopback() {
    let v4 = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let port = v4.local_addr().unwrap().port();
    let Some(v6) = loopback_v6_listener(&format!("127.0.0.1:{port}")).await else {
        // This machine has IPv6 turned off; there is nothing to listen on.
        return;
    };
    let addr = v6.local_addr().unwrap();
    assert_eq!(addr.ip(), std::net::IpAddr::V6(std::net::Ipv6Addr::LOCALHOST));
    assert_eq!(addr.port(), port);
    let all = loopback_v6_listener("0.0.0.0:0").await;
    assert!(all.is_none_or(|l| l.local_addr().unwrap().ip().is_loopback()));
}

#[tokio::test]
async fn no_ipv6_listener_for_a_lan_address_or_an_ipv6_bind() {
    assert!(loopback_v6_listener("192.168.0.46:8490").await.is_none());
    assert!(loopback_v6_listener("[::1]:8490").await.is_none());
    assert!(loopback_v6_listener("not an address").await.is_none());
}
