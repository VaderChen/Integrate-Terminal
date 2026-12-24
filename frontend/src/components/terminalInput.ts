/**
 * 依輸入順序送出終端資料。後端會並行處理各次呼叫，連續呼叫可能調換先後；
 * 等待期間的輸入合併為一次送出，第一個字元仍立即送出，不增加延遲。
 */
export function createTerminalInput(send: (data: string) => Promise<unknown> | undefined) {
  let pending = '';
  let sending = false;
  const flush = async () => {
    sending = true;
    while (pending) {
      const data = pending;
      pending = '';
      try {
        await send(data);
      } catch {
        // 連線結束由 ssh:closed／ssh:error 事件通知，這裡不重送使用者輸入。
      }
    }
    sending = false;
  };
  return (data: string) => {
    pending += data;
    if (!sending) void flush();
  };
}
