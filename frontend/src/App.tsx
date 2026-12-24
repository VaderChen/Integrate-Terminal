import { useEffect, useMemo, useRef, useState } from 'react';
import { FontAwesomeIcon } from '@fortawesome/react-fontawesome';
import { faAngleLeft, faAngleRight, faAngleUp, faGear, faLock, faPlus, faUnlock, faXmark } from '@fortawesome/free-solid-svg-icons';
import type { ActionDialogState, ConnectDialogState, HostTrustDialogState, PathContextMenuState, SiteFolderDialogState, TerminalPreferences, TerminalUploadConfirmState } from './appTypes';
import { buildBlankSite, canSaveSite, extractErrorMessage, fallbackBootstrap, fallbackPurchaseStatus, sortEntries, withParentEntry } from './appUtils';
import { ConnectMethodModal, FileActionContextMenu, FileActionModal, HostTrustModal, PathContextMenu, SiteFolderActionModal, TerminalUploadConfirmModal } from './components/AppOverlays';
import { ConnectForm } from './components/ConnectForm';
import { FilePanel } from './components/FilePanel';
import type { FileContextMenuRequest } from './components/FilePanel';
import { useConnectionActions } from './hooks/useConnectionActions';
import { useFileActions } from './hooks/useFileActions';
import { useFilePanels } from './hooks/useFilePanels';
import { useSettingsActions } from './hooks/useSettingsActions';
import { useSiteLibraryActions } from './hooks/useSiteLibraryActions';
import { useUpdateActions } from './hooks/useUpdateActions';
import { UpdateDialog } from './components/UpdateDialog';
import { useTransferActions } from './hooks/useTransferActions';
import { useTerminalEvents } from './hooks/useTerminalEvents';
import { SSHConsolePanel } from './components/SSHConsolePanel';
import { SettingsModal } from './components/SettingsModal';
import { SiteList } from './components/SiteList';
import { TabBar } from './components/TabBar';
import { TransferPanel } from './components/TransferPanel';
import { getMessages, resolveLocale } from './i18n';
import type { Config, FileSortState, LogItem, PurchaseStatus, Site, Tab, TransferItem } from './types';

const plainTextInputProps = {
  autoCapitalize: 'none' as const,
  autoCorrect: 'off' as const,
  autoComplete: 'off',
  spellCheck: false,
};

export default function App() {
  const [sites, setSites] = useState<Site[]>([]);
  const [tabs, setTabs] = useState<Tab[]>([]);
  const [activeTabId, setActiveTabId] = useState('');
  const [transfers, setTransfers] = useState<TransferItem[]>([]);
  const [logs, setLogs] = useState<LogItem[]>([]);
  const [defaultLocalPath, setDefaultLocalPath] = useState(fallbackBootstrap.defaultLocalPath);
  const [draftSite, setDraftSite] = useState<Site>(buildBlankSite(fallbackBootstrap.defaultLocalPath));
  const [draftSiteBaseline, setDraftSiteBaseline] = useState<Site>(buildBlankSite(fallbackBootstrap.defaultLocalPath));
  const [siteEditorOpen, setSiteEditorOpen] = useState(false);
  const siteEditorBackdropPressed = useRef(false);
  const [config, setConfig] = useState<Config>(fallbackBootstrap.config);
  const [purchaseStatus, setPurchaseStatus] = useState<PurchaseStatus>(fallbackPurchaseStatus);
  const [localSort, setLocalSort] = useState<FileSortState>({ key: 'name', direction: 'asc' });
  const [remoteSort, setRemoteSort] = useState<FileSortState>({ key: 'name', direction: 'asc' });
  const [formExpanded, setFormExpanded] = useState(false);
  const [errorMessage, setErrorMessage] = useState('');
  const [storageError, setStorageError] = useState('');
  const [bootstrapAttempt, setBootstrapAttempt] = useState(0);
  const [settingsOpen, setSettingsOpen] = useState(false);
  const [contextMenu, setContextMenu] = useState<FileContextMenuRequest | null>(null);
  const [pathContextMenu, setPathContextMenu] = useState<PathContextMenuState | null>(null);
  const [actionDialog, setActionDialog] = useState<ActionDialogState | null>(null);
  const [connectDialog, setConnectDialog] = useState<ConnectDialogState | null>(null);
  const [hostTrustDialog, setHostTrustDialog] = useState<HostTrustDialogState | null>(null);
  const [terminalUploadConfirmDialog, setTerminalUploadConfirmDialog] = useState<TerminalUploadConfirmState | null>(null);
  const [siteFolderDialog, setSiteFolderDialog] = useState<SiteFolderDialogState | null>(null);
  const [connectingMode, setConnectingMode] = useState<'ssh' | 'sftp' | 'telnet' | 'ftp' | null>(null);
  const [directoryName, setDirectoryName] = useState('');
  const [renameValue, setRenameValue] = useState('');
  const [siteFolderName, setSiteFolderName] = useState('');
  const [collapsedPanelsByTabId, setCollapsedPanelsByTabId] = useState<Record<string, boolean>>({});
  const [transferPanelExpanded, setTransferPanelExpanded] = useState(false);
  const [loading, setLoading] = useState(true);
  const [sidebarCollapsed, setSidebarCollapsed] = useState(false);
  const [terminalPreferences, setTerminalPreferences] = useState<Record<string, TerminalPreferences>>({});
  const activeTabRef = useRef<Tab | null>(null);
  const tabsRef = useRef<Tab[]>([]);
  const closeTerminalTabOnDisconnectRef = useRef(true);
  const restoreTransferPanelExpandedRef = useRef<boolean | null>(null);
  const restoreTransferPanelTimerRef = useRef<number | null>(null);
  const terminalUploadConfirmResolverRef = useRef<((confirmed: boolean) => void) | null>(null);
  const locale = useMemo(() => resolveLocale(config.language), [config.language]);
  const t = useMemo(() => getMessages(locale), [locale]);
  const updates = useUpdateActions(locale);
  const brandEyebrowLabel = purchaseStatus.proUnlock ? `${t.brandEyebrow} Pro` : t.brandEyebrow;
  const draftCanSave = useMemo(() => canSaveSite(draftSite), [draftSite]);
  const draftIsDirty = useMemo(() => serializeSiteDraft(draftSite) !== serializeSiteDraft(draftSiteBaseline), [draftSite, draftSiteBaseline]);
  const selectVisibleTabs = (items: Tab[]) => items.filter((tab) => !tab.hidden);
  const getPreferredVisibleTabId = (items: Tab[], preferredTabId = '') =>
    selectVisibleTabs(items).find((tab) => tab.id === preferredTabId)?.id ?? selectVisibleTabs(items)[0]?.id ?? '';

  useEffect(() => {
    let cancelled = false;

    const load = async () => {
      try {
        const payload = (await window.go?.app?.App?.Bootstrap?.()) ?? fallbackBootstrap;
        if (cancelled) {
          return;
        }

        const nextConfig = {
          ...fallbackBootstrap.config,
          ...payload.config,
          proUnlock: payload.config?.proUnlock ?? false,
          closeTerminalTabOnDisconnect: payload.config?.closeTerminalTabOnDisconnect ?? true,
          showHiddenFiles: payload.config?.showHiddenFiles ?? false,
          showTrayIcon: payload.config?.showTrayIcon ?? false,
          rememberWindowPosition: payload.config?.rememberWindowPosition ?? false,
          telnetLocalEcho: payload.config?.telnetLocalEcho ?? true,
          disableFolderCompression: payload.config?.disableFolderCompression ?? false,
          restServerEnabled: payload.config?.restServerEnabled ?? false,
          restServerPort: payload.config?.restServerPort ?? 18080,
          language: payload.config?.language ?? '',
          theme: payload.config?.theme ?? 'neutral',
          siteFolders: payload.config?.siteFolders ?? [],
        };
        const nextDefaultLocalPath = payload.defaultLocalPath || fallbackBootstrap.defaultLocalPath;
        setStorageError(payload.storageError ?? '');
        setSites(payload.sites);
        setTabs(payload.tabs);
        setConfig(nextConfig);
        setDefaultLocalPath(nextDefaultLocalPath);
        setTransfers(payload.transfers);
        setLogs(payload.logs);
        setActiveTabId(getPreferredVisibleTabId(payload.tabs, nextConfig.lastActiveTab));
        const blankSite = buildBlankSite(nextDefaultLocalPath);
        setDraftSite(blankSite);
        setDraftSiteBaseline(blankSite);
        setLoading(false);

        void (async () => {
          try {
            const nextPurchaseStatus = (await window.go?.app?.App?.GetPurchaseStatus?.()) ?? fallbackPurchaseStatus;
            if (!cancelled) {
              setPurchaseStatus(nextPurchaseStatus);
            }
          } catch {
          }
        })();
      } catch (error) {
        if (!cancelled) {
          setStorageError(extractErrorMessage(error, t.connectionFailed));
          setLoading(false);
        }
      }
    };

    void load();

    return () => {
      cancelled = true;
    };
  }, [bootstrapAttempt]);

  const visibleTabs = useMemo(() => tabs.filter((tab) => !tab.hidden), [tabs]);
  const activeTab = useMemo(
    () => visibleTabs.find((tab) => tab.id === activeTabId) ?? visibleTabs[0] ?? null,
    [activeTabId, visibleTabs],
  );
  const isSuccessBanner = errorMessage.startsWith('SSH drag upload completed:') || errorMessage.startsWith('SUCCESS:');
  const bannerMessage = errorMessage.startsWith('SUCCESS:') ? errorMessage.slice('SUCCESS:'.length) : errorMessage;
  const localPanelCollapsed = activeTab ? (collapsedPanelsByTabId[activeTab.id] ?? true) : true;
  const localPanelHiddenForActiveTab = activeTab?.mode === 'terminal';
  const isLocalPanelCollapsed = localPanelCollapsed || localPanelHiddenForActiveTab;
  activeTabRef.current = activeTab;
  tabsRef.current = tabs;
  const { localFiles, remoteFiles, localPanelReady, remotePanelReady, invalidatePanels, refreshPanels, refreshPanelsForPaths } =
    useFilePanels(activeTab, activeTabRef, setErrorMessage);

  useEffect(() => {
    setCollapsedPanelsByTabId((current) => {
      const next = Object.fromEntries(tabs.map((tab) => [tab.id, current[tab.id] ?? true]));
      const currentKeys = Object.keys(current);
      const nextKeys = Object.keys(next);
      if (currentKeys.length === nextKeys.length && currentKeys.every((key) => current[key] === next[key])) {
        return current;
      }
      return next;
    });
  }, [tabs]);

  useEffect(() => {
    closeTerminalTabOnDisconnectRef.current = config.closeTerminalTabOnDisconnect;
  }, [config.closeTerminalTabOnDisconnect]);

  useEffect(() => {
    if (restoreTransferPanelExpandedRef.current === null) {
      return;
    }
    const hasActiveTransfers = transfers.some((item) => item.status === 'running' || item.status === 'paused');
    if (hasActiveTransfers) {
      if (restoreTransferPanelTimerRef.current !== null) {
        window.clearTimeout(restoreTransferPanelTimerRef.current);
        restoreTransferPanelTimerRef.current = null;
      }
      return;
    }
    if (restoreTransferPanelTimerRef.current !== null) {
      return;
    }
    restoreTransferPanelTimerRef.current = window.setTimeout(() => {
      setTransferPanelExpanded(restoreTransferPanelExpandedRef.current ?? false);
      restoreTransferPanelExpandedRef.current = null;
      restoreTransferPanelTimerRef.current = null;
    }, 1200);
  }, [transfers]);

  useEffect(() => () => {
    if (restoreTransferPanelTimerRef.current !== null) {
      window.clearTimeout(restoreTransferPanelTimerRef.current);
    }
  }, []);

  useEffect(() => {
    const closeMenu = () => {
      setContextMenu(null);
      setPathContextMenu(null);
    };
    window.addEventListener('click', closeMenu);
    window.addEventListener('blur', closeMenu);
    return () => {
      window.removeEventListener('click', closeMenu);
      window.removeEventListener('blur', closeMenu);
    };
  }, []);

  useEffect(() => {
    const preventNativeContextMenu = (event: MouseEvent) => {
      event.preventDefault();
    };

    window.addEventListener('contextmenu', preventNativeContextMenu);
    return () => {
      window.removeEventListener('contextmenu', preventNativeContextMenu);
    };
  }, []);

  const visibleLocalFiles = useMemo(
    () => localPanelReady ? sortEntries(withParentEntry(localFiles, activeTab?.localPath ?? '', 'local'), localSort) : [],
    [activeTab?.localPath, localFiles, localSort, localPanelReady],
  );

  const visibleRemoteFiles = useMemo(
    () => remotePanelReady ? sortEntries(withParentEntry(remoteFiles, activeTab?.remotePath ?? '', 'remote'), remoteSort) : [],
    [activeTab?.remotePath, remoteFiles, remoteSort, remotePanelReady],
  );

  useEffect(() => {
    setContextMenu(null);
    setPathContextMenu(null);
  }, [activeTab?.id, activeTab?.localPath, activeTab?.remotePath]);


  const {
    handleOpenNewSiteDialog,
    handleOpenEditSiteDialog,
    handleCloseSiteEditor,
    handleSaveSite,
    handleDeleteSite,
    handleCopySite,
    handleSortSitesByName,
    handleOpenCreateSiteFolder,
    handlePromptRenameSiteFolder,
    handleSortSiteFolders,
    handlePromptDeleteSiteFolder,
    handleConfirmSiteFolderDialog,
    handleReorderSites,
    handleMoveSiteToFolder,
    handleReorderSiteFolders,
  } = useSiteLibraryActions({
    t: { connectionFailed: t.connectionFailed, siteCopySuffix: t.siteCopySuffix },
    defaultLocalPath,
    sites,
    draftSite,
    draftSiteBaseline,
    siteFolderName,
    siteFolderDialog,
    setSites,
    setConfig,
    setDraftSite,
    setDraftSiteBaseline,
    setSiteEditorOpen,
    setFormExpanded,
    setErrorMessage,
    setSiteFolderName,
    setSiteFolderDialog,
  });


  const handleReorderTabs = async (tabIDs: string[]) => {
    const nextTabs = await window.go?.app?.App?.ReorderTabs?.(tabIDs);
    if (nextTabs) {
      setTabs(nextTabs);
    }
  };

  const handlePickLocalPath = async () => {
    const currentTab = activeTabRef.current;
    if (!currentTab || currentTab.mode === 'terminal') return;

    const selectedPath = await window.go?.app?.App?.SelectDirectory?.();
    if (!selectedPath) {
      return;
    }

    await handleNavigatePaths(currentTab, selectedPath, currentTab.remotePath);
  };

  const handleSubmitRemotePath = async (nextRemotePath: string) => {
    const currentTab = activeTabRef.current;
    const trimmedPath = nextRemotePath.trim();
    if (!currentTab || currentTab.mode === 'terminal' || !trimmedPath) return;
    await handleNavigatePaths(currentTab, currentTab.localPath, trimmedPath);
  };

  const handleOpenSite = async (site: Site) => {
    setConnectDialog({ site });
  };

  const {
    handleConfirmConnect,
    handleApproveHost,
    handleCloseTab,
    handleTerminalSessionClosed,
    handleOpenSFTPFromTerminal,
    handleOpenLocalTerminal,
    handleOpenSSHFromFileTab,
  } = useConnectionActions({
    t: { connectionFailed: t.connectionFailed },
    tabsRef,
    activeTabRef,
    setTabs,
    setActiveTabId,
    setErrorMessage,
    setConnectDialog,
    hostTrustDialog,
    setHostTrustDialog,
    setConnectingMode,
    setTerminalPreferences,
  });

  useTerminalEvents({
    tabs,
    setTabs,
    closeTerminalTabOnDisconnect: config.closeTerminalTabOnDisconnect,
    onSessionClosed: handleTerminalSessionClosed,
  });

  const handlePathContextMenu = (request: PathContextMenuState) => {
    if (request.tabId !== activeTabRef.current?.id || !(request.side === 'local' ? localPanelReady : remotePanelReady)) return;
    setContextMenu(null);
    setPathContextMenu(request);
  };

  const handleOpenPathFromContextMenu = async () => {
    if (!pathContextMenu) return;

    try {
      if (pathContextMenu.side === 'local') {
        await window.go?.app?.App?.OpenLocalPath?.(pathContextMenu.path);
      } else {
        const currentTab = tabsRef.current.find(tab => tab.id === pathContextMenu.tabId);
        if (!currentTab || currentTab.mode === 'terminal') return;
        await handleOpenSSHFromFileTab({ ...currentTab, remotePath: pathContextMenu.path });
      }

      setPathContextMenu(null);
      setErrorMessage('');
    } catch (error) {
      setErrorMessage(extractErrorMessage(error, t.connectionFailed));
    }
  };

  const handleCopyPathFromContextMenu = async () => {
    if (!pathContextMenu) return;

    try {
      await navigator.clipboard.writeText(pathContextMenu.path);
      setPathContextMenu(null);
      setErrorMessage('');
    } catch (error) {
      setErrorMessage(extractErrorMessage(error, t.connectionFailed));
    }
  };

  const {
    handleFontScaleChange,
    handleLanguageChange,
    handleThemeChange,
    handleShowHiddenFilesChange,
    handleShowTrayIconChange,
    handleRememberWindowPositionChange,
    handleTelnetLocalEchoChange,
    handleFolderCompressionChange,
    handleRESTServerEnabledChange,
    handleRESTServerPortChange,
    handleRestoreTabsChange,
    handleCloseTerminalTabOnDisconnectChange,
  } = useSettingsActions({
    config,
    setConfig,
    activeTabRef,
    refreshPanels,
  });

  const toggleSort = (side: 'local' | 'remote', key: FileSortState['key']) => {
    const setter = side === 'local' ? setLocalSort : setRemoteSort;
    setter((current) => ({
      key,
      direction: current.key === key && current.direction === 'asc' ? 'desc' : 'asc',
    }));
  };

  const {
    handleClearCompletedTransfers,
    handleClearAllTransfers,
    handleCancelTransfer,
    handleTogglePauseTransfer,
    handleTogglePauseAllTransfers,
    handleClearLogs,
    handleDropToRemote,
    handleDropToRemoteDirectory,
    handleDropToTerminal,
    handleDropToLocal,
    handleDropToLocalDirectory,
    handleDownloadEntryTo,
  } = useTransferActions({
    t: { connectionFailed: t.connectionFailed },
    activeTabRef,
    tabsRef,
    canAcceptFileDrop: () => remotePanelReady,
    setTransfers,
    setLogs,
    setErrorMessage,
    refreshPanelsForPaths,
    onTerminalUploadStateChange: (active) => {
      if (!active) {
        return;
      }
      if (restoreTransferPanelExpandedRef.current === null) {
        restoreTransferPanelExpandedRef.current = transferPanelExpanded;
      }
      setTransferPanelExpanded(true);
    },
    requestTerminalDropConfirm: (paths, remotePath) =>
      new Promise<boolean>((resolve) => {
        terminalUploadConfirmResolverRef.current?.(false);
        terminalUploadConfirmResolverRef.current = resolve;
        setTerminalUploadConfirmDialog({ paths, remotePath });
      }),
  });

  const handleCloseTerminalUploadConfirm = () => {
    terminalUploadConfirmResolverRef.current?.(false);
    terminalUploadConfirmResolverRef.current = null;
    setTerminalUploadConfirmDialog(null);
  };

  const handleConfirmTerminalUpload = () => {
    terminalUploadConfirmResolverRef.current?.(true);
    terminalUploadConfirmResolverRef.current = null;
    setTerminalUploadConfirmDialog(null);
  };

  const {
    handleNavigatePaths,
    handleOpenDirectory,
    handleFileContextMenu,
    handleOpenEntry,
    handleExecuteEntry,
    handleCreateDirectory,
    handleDeleteEntry,
    handleRenameEntry,
    handleConfirmActionDialog,
    handleRefreshCurrentPanel,
    handleMoveEntriesToDirectory,
    handleInvalidMoveTarget,
    resetDialogState,
  } = useFileActions({
    t: {
      connectionFailed: t.connectionFailed,
      moveCompleted: t.moveCompleted,
      moveIntoSelfFailed: t.moveIntoSelfFailed,
    },
    activeTab,
    activeTabRef,
    tabsRef,
    contextMenu,
    actionDialog,
    directoryName,
    renameValue,
    setTabs,
    setContextMenu,
    setActionDialog,
    setDirectoryName,
    setRenameValue,
    setErrorMessage,
    invalidatePanels,
    refreshPanels,
    refreshPanelsForPaths,
  });

  if (loading) {
    return <div className="loading-shell">{t.loading}</div>;
  }

  return (
    <div className={`app-shell font-scale-${config.fontScale} app-theme-${config.theme} ${sidebarCollapsed ? 'sidebar-collapsed' : ''}`}>
      <aside className={`sidebar ${sidebarCollapsed ? 'collapsed' : ''}`}>
        <div className="brand">
          <div className="brand-top">
            {!sidebarCollapsed ? <p className="eyebrow">{brandEyebrowLabel}</p> : null}
            <div className="brand-header-actions">
              {!sidebarCollapsed ? (
                <button
                  className="site-view-button brand-settings-button"
                  onClick={() => setSettingsOpen(true)}
                  aria-label={t.settingsButton}
                  title={t.settingsButton}
                >
                  <FontAwesomeIcon icon={faGear} />
                </button>
              ) : null}
              <button
                className="site-view-button brand-toggle-button"
                onClick={() => setSidebarCollapsed((value) => !value)}
                aria-label={sidebarCollapsed ? t.expand : t.collapse}
                title={sidebarCollapsed ? t.expand : t.collapse}
              >
                <FontAwesomeIcon icon={sidebarCollapsed ? faAngleRight : faAngleLeft} />
              </button>
            </div>
          </div>
          {!sidebarCollapsed && t.brandTitle ? <h1>{t.brandTitle}</h1> : null}
          {!sidebarCollapsed ? <span>{t.brandSubtitle}</span> : null}
        </div>
        {sidebarCollapsed ? (
          <section className="card sidebar-mini-actions">
            <div className="sidebar-mini-site-list" role="list" aria-label={t.siteListTitle}>
              {sites.map((site) => (
                <button
                  key={site.id}
                  className="site-view-button sidebar-mini-site-button"
                  onClick={() => handleOpenSite(site)}
                  aria-label={site.name || site.host}
                  title={`${site.name || site.host} | ${site.protocol.toUpperCase()} | ${site.username}@${site.host}:${site.port}`}
                >
                  <span className={`protocol-badge ${site.protocol}`} aria-hidden="true">
                    <FontAwesomeIcon icon={site.protocol === 'sftp' ? faLock : faUnlock} />
                  </span>
                </button>
              ))}
            </div>
          </section>
        ) : (
          <>
            <SiteList
              locale={locale}
              sites={sites}
              siteFolders={config.siteFolders}
              onOpenSite={handleOpenSite}
              onCopySite={handleCopySite}
              onDeleteSite={handleDeleteSite}
              onSortByName={handleSortSitesByName}
              onCreateFolder={handleOpenCreateSiteFolder}
              onSortFolders={() => void handleSortSiteFolders()}
              onRenameFolder={handlePromptRenameSiteFolder}
              onDeleteFolder={handlePromptDeleteSiteFolder}
              onReorderSites={(siteIDs) => void handleReorderSites(siteIDs)}
              onReorderFolders={(folderNames) => void handleReorderSiteFolders(folderNames)}
              onMoveSiteToFolder={(siteId, folder) => void handleMoveSiteToFolder(siteId, folder)}
              onEditSite={handleOpenEditSiteDialog}
            />
            <button
              type="button"
              className="card site-editor-open-button"
              onClick={handleOpenNewSiteDialog}
              aria-label={t.quickAdd}
              title={t.quickAdd}
            >
              <FontAwesomeIcon icon={faPlus} />
              <span>{t.quickAdd}</span>
            </button>
          </>
        )}
      </aside>

      {siteEditorOpen ? (
        <div
          className="modal-overlay"
          role="presentation"
          onPointerDownCapture={(event) => {
            siteEditorBackdropPressed.current = event.button === 0 && event.target === event.currentTarget;
          }}
          onPointerUpCapture={(event) => {
            siteEditorBackdropPressed.current &&= event.target === event.currentTarget;
          }}
          onPointerCancelCapture={() => { siteEditorBackdropPressed.current = false; }}
          onClick={(event) => {
            const close = siteEditorBackdropPressed.current && event.target === event.currentTarget;
            siteEditorBackdropPressed.current = false;
            if (close) handleCloseSiteEditor();
          }}
        >
          <div className="settings-modal site-editor-modal" onClick={(event) => event.stopPropagation()} role="dialog" aria-modal="true" aria-labelledby="site-editor-title">
            <ConnectForm
              locale={locale}
              draft={draftSite}
              onChange={setDraftSite}
              onSave={handleSaveSite}
              canSave={draftCanSave}
              isDirty={draftIsDirty}
              expanded={formExpanded}
              onToggle={() => setFormExpanded((value) => !value)}
              onClose={handleCloseSiteEditor}
              dialogTitleId="site-editor-title"
              variant="dialog"
            />
          </div>
        </div>
      ) : null}

      <UpdateDialog locale={locale} result={updates.result} actionBusy={updates.busy} actionResult={updates.actionResult} actionError={updates.error} progress={updates.progress} onClose={updates.close} onStartUpdate={() => void updates.start()} />
      <SettingsModal
        updateChecking={updates.checking}
        updateFeedback={updates.feedback}
        onCheckForUpdates={() => void updates.check()}
        open={settingsOpen}
        onClose={() => setSettingsOpen(false)}
        config={config}
        locale={locale}
        onLanguageChange={handleLanguageChange}
        onThemeChange={handleThemeChange}
        onRestoreTabsChange={handleRestoreTabsChange}
        onCloseTerminalTabOnDisconnectChange={handleCloseTerminalTabOnDisconnectChange}
        onShowHiddenFilesChange={handleShowHiddenFilesChange}
        onShowTrayIconChange={handleShowTrayIconChange}
        onRememberWindowPositionChange={handleRememberWindowPositionChange}
        onTelnetLocalEchoChange={handleTelnetLocalEchoChange}
        onFolderCompressionChange={handleFolderCompressionChange}
        onRESTServerEnabledChange={handleRESTServerEnabledChange}
        onRESTServerPortChange={handleRESTServerPortChange}
        onFontScaleChange={handleFontScaleChange}
      />

      <main className="workspace">
        <section className="workspace-tabs">
            <TabBar
              locale={locale}
            tabs={visibleTabs}
            activeTabId={activeTab?.id ?? ''}
            onSelectTab={setActiveTabId}
            onCloseTab={handleCloseTab}
            onReorderTabs={(tabIDs) => void handleReorderTabs(tabIDs)}
            onOpenLocalTerminal={handleOpenLocalTerminal}
          />
        </section>

          <section className="workspace-body">
          {storageError ? (
            <div className="error-banner" role="alert">
              <span>{t.storageLoadFailed}<br />{storageError}</span>
              <button type="button" className="ghost" disabled={loading} onClick={() => {
                setLoading(true);
                setBootstrapAttempt(attempt => attempt + 1);
              }}>{t.storageRetry}</button>
            </div>
          ) : null}
          {errorMessage ? (
            <div className={`error-banner ${isSuccessBanner ? 'success-banner' : ''}`}>
              <span>{bannerMessage}</span>
              <button
                className={`error-banner-close ${isSuccessBanner ? 'success-banner-close' : ''}`}
                onClick={() => setErrorMessage('')}
                aria-label={t.close}
                title={t.close}
              >
                <FontAwesomeIcon icon={faXmark} />
              </button>
            </div>
          ) : null}
          <section className={`panels-shell ${isLocalPanelCollapsed ? 'local-panel-collapsed' : ''}`}>
            <button
              className="panel-collapse-handle"
              onClick={() => {
                if (!activeTab) return;
                setCollapsedPanelsByTabId((current) => ({
                  ...current,
                  [activeTab.id]: !(current[activeTab.id] ?? true),
                }));
              }}
              disabled={localPanelHiddenForActiveTab}
              aria-label={isLocalPanelCollapsed ? `${t.expand}${t.localFiles}` : `${t.collapse}${t.localFiles}`}
              title={isLocalPanelCollapsed ? `${t.expand}${t.localFiles}` : `${t.collapse}${t.localFiles}`}
            >
              <FontAwesomeIcon icon={isLocalPanelCollapsed ? faAngleRight : faAngleLeft} />
            </button>
            <section className={`panels ${isLocalPanelCollapsed ? 'local-panel-collapsed' : ''}`}>
              {isLocalPanelCollapsed ? null : (
                <FilePanel
                  key={`${activeTab?.id}:local`}
                  location={activeTab}
                  disabled={!localPanelReady}
                  locale={locale}
                  title={t.localFiles}
                  path={activeTab?.localPath ?? defaultLocalPath}
                  entries={visibleLocalFiles}
                  side="local"
                  sortState={localSort}
                  onSort={(key) => toggleSort('local', key)}
                  onRefresh={() => void handleRefreshCurrentPanel()}
                  onDropFiles={(paths) => { if (activeTab) void handleDropToLocal(activeTab, paths); }}
                  onDropFilesToDirectory={(paths, targetDirectory) => {
                    if (activeTab) void handleDropToLocalDirectory(activeTab, paths, targetDirectory);
                  }}
                  onMoveEntriesToDirectory={(paths, targetDirectory) => {
                    if (activeTab) void handleMoveEntriesToDirectory(activeTab, 'local', paths, targetDirectory);
                  }}
                  onInvalidMoveToDirectory={handleInvalidMoveTarget}
                  onOpenDirectory={(entry) => { if (activeTab) void handleOpenDirectory(activeTab, entry); }}
                  onPickPath={() => void handlePickLocalPath()}
                  onContextMenuRequest={handleFileContextMenu}
                  onPathContextMenuRequest={handlePathContextMenu}
                />
              )}
              {activeTab?.mode === 'terminal' ? (
                <SSHConsolePanel
                  locale={locale}
                  sessionId={activeTab.sessionId}
                  canOpenSFTP={activeTab.protocol === 'ssh'}
                  onDropLocalPaths={(paths, remotePath) => {
                    const uploadTab = { ...activeTab };
                    void (async () => {
                      const confirmed = await new Promise<boolean>((resolve) => {
                        terminalUploadConfirmResolverRef.current?.(false);
                        terminalUploadConfirmResolverRef.current = resolve;
                        setTerminalUploadConfirmDialog({ paths, remotePath: remotePath || activeTab.remotePath });
                      });
                      if (!confirmed) {
                        return;
                      }
                      await handleDropToTerminal(uploadTab, paths, remotePath || uploadTab.remotePath);
                    })();
                  }}
                  enableLocalEcho={activeTab.protocol === 'telnet' && config.telnetLocalEcho}
                  themeId={terminalPreferences[activeTab.sessionId]?.themeId ?? 'ubuntu'}
                  fontScale={terminalPreferences[activeTab.sessionId]?.fontScale ?? 'medium'}
                  fontFamilyId={terminalPreferences[activeTab.sessionId]?.fontFamilyId ?? 'SF Mono'}
                  onThemeChange={(themeId) => {
                    setTerminalPreferences((current) => ({
                      ...current,
                      [activeTab.sessionId]: {
                        themeId,
                        fontScale: current[activeTab.sessionId]?.fontScale ?? 'medium',
                        fontFamilyId: current[activeTab.sessionId]?.fontFamilyId ?? 'SF Mono',
                      },
                    }));
                  }}
                  onFontScaleChange={(fontScale) => {
                    setTerminalPreferences((current) => ({
                      ...current,
                      [activeTab.sessionId]: {
                        themeId: current[activeTab.sessionId]?.themeId ?? 'ubuntu',
                        fontScale,
                        fontFamilyId: current[activeTab.sessionId]?.fontFamilyId ?? 'SF Mono',
                      },
                    }));
                  }}
                  onFontFamilyChange={(fontFamilyId) => {
                    setTerminalPreferences((current) => ({
                      ...current,
                      [activeTab.sessionId]: {
                        themeId: current[activeTab.sessionId]?.themeId ?? 'ubuntu',
                        fontScale: current[activeTab.sessionId]?.fontScale ?? 'medium',
                        fontFamilyId,
                      },
                    }));
                  }}
                  onOpenSFTP={() => {
                    void handleOpenSFTPFromTerminal();
                  }}
                  onClose={() => {
                    void handleCloseTab(activeTab.id);
                  }}
                />
              ) : (
                <FilePanel
                  key={`${activeTab?.id}:remote`}
                  location={activeTab}
                  disabled={!remotePanelReady || !activeTab?.connected}
                  locale={locale}
                  title={t.remoteFiles}
                  path={activeTab?.remotePath ?? '/'}
                  entries={visibleRemoteFiles}
                  side="remote"
                  sortState={remoteSort}
                  onSort={(key) => toggleSort('remote', key)}
                  onRefresh={() => void handleRefreshCurrentPanel()}
                  onDropFiles={(paths) => { if (activeTab) void handleDropToRemote(activeTab, paths); }}
                  onDropFilesToDirectory={(paths, targetDirectory) => {
                    if (activeTab) void handleDropToRemoteDirectory(activeTab, paths, targetDirectory);
                  }}
                  onMoveEntriesToDirectory={(paths, targetDirectory) => {
                    if (activeTab) void handleMoveEntriesToDirectory(activeTab, 'remote', paths, targetDirectory);
                  }}
                  onInvalidMoveToDirectory={handleInvalidMoveTarget}
                  onOpenDirectory={(entry) => { if (activeTab) void handleOpenDirectory(activeTab, entry); }}
                  onSubmitPath={(path) => void handleSubmitRemotePath(path)}
                  onContextMenuRequest={handleFileContextMenu}
                  onPathContextMenuRequest={handlePathContextMenu}
                />
              )}
            </section>
          </section>

          <TransferPanel
            locale={locale}
            transfers={transfers}
            logs={logs}
            expanded={transferPanelExpanded}
            terminalMode={activeTab?.mode === 'terminal'}
            onExpandedChange={setTransferPanelExpanded}
            onClearCompleted={handleClearCompletedTransfers}
            onClearAll={handleClearAllTransfers}
            onTogglePauseAll={handleTogglePauseAllTransfers}
            onClearLogs={handleClearLogs}
            onCancelTransfer={handleCancelTransfer}
            onTogglePauseTransfer={handleTogglePauseTransfer}
          />
        </section>
      </main>

      {contextMenu ? (
        <FileActionContextMenu
          request={contextMenu}
          locale={locale}
          onClose={() => setContextMenu(null)}
          onOpenEntry={() => void handleOpenEntry()}
          onExecuteEntry={() => void handleExecuteEntry()}
          onCreateDirectory={handleCreateDirectory}
          onRenameEntry={handleRenameEntry}
          onDeleteEntry={handleDeleteEntry}
          onDownloadEntryTo={() => {
            if (!contextMenu?.entry) return;
            setContextMenu(null);
            const tab = tabsRef.current.find(item => item.id === contextMenu.tabId);
            if (tab && tab.remotePath === contextMenu.basePath) void handleDownloadEntryTo({ ...tab }, contextMenu.entry.path);
          }}
          onRefresh={() => void handleRefreshCurrentPanel()}
        />
      ) : null}
      {pathContextMenu ? (
        <PathContextMenu
          request={pathContextMenu}
          locale={locale}
          onClose={() => setPathContextMenu(null)}
          onOpenPath={() => void handleOpenPathFromContextMenu()}
          onCopyPath={() => void handleCopyPathFromContextMenu()}
        />
      ) : null}
      {connectDialog ? (
        <ConnectMethodModal
          dialog={connectDialog}
          locale={locale}
          connectingMode={connectingMode}
          onClose={() => setConnectDialog(null)}
          onConfirm={(mode) => void handleConfirmConnect(connectDialog.site, mode)}
        />
      ) : null}
      {hostTrustDialog ? (
        <HostTrustModal
          dialog={hostTrustDialog}
          locale={locale}
          onApprove={() => void handleApproveHost()}
          onClose={() => setHostTrustDialog(null)}
        />
      ) : null}
      {actionDialog ? (
        <FileActionModal
          dialog={actionDialog}
          locale={locale}
          directoryName={directoryName}
          renameValue={renameValue}
          plainTextInputProps={plainTextInputProps}
          onDirectoryNameChange={setDirectoryName}
          onRenameValueChange={setRenameValue}
          onConfirm={() => void handleConfirmActionDialog()}
          onClose={resetDialogState}
        />
      ) : null}
      {terminalUploadConfirmDialog ? (
        <TerminalUploadConfirmModal
          dialog={terminalUploadConfirmDialog}
          locale={locale}
          onConfirm={handleConfirmTerminalUpload}
          onClose={handleCloseTerminalUploadConfirm}
        />
      ) : null}
      {siteFolderDialog ? (
        <SiteFolderActionModal
          dialog={siteFolderDialog}
          locale={locale}
          folderName={siteFolderName}
          plainTextInputProps={plainTextInputProps}
          onFolderNameChange={setSiteFolderName}
          onConfirm={() => void handleConfirmSiteFolderDialog()}
          onClose={() => {
            setSiteFolderDialog(null);
            setSiteFolderName('');
          }}
        />
      ) : null}
    </div>
  );
}

function serializeSiteDraft(site: Site) {
  return JSON.stringify({
    id: site.id,
    name: site.name,
    protocol: site.protocol,
    host: site.host,
    port: site.port,
    username: site.username,
    password: site.password,
    ppkPath: site.ppkPath,
    ppkPassphrase: site.ppkPassphrase,
    tags: site.tags ?? [],
    localPath: site.localPath,
    remotePath: site.remotePath,
  });
}
