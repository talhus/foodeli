import { create } from "zustand";
import { persist, createJSONStorage } from "zustand/middleware";

export interface NotificationItem {
  id: string;
  type: "order.created" | "payment.succeeded" | string;
  title: string;
  message: string;
  order_id: string;
  created_at: string;
  read: boolean;
}

export type NotificationInput = Omit<NotificationItem, "id" | "read"> & {
  id?: string;
};

const MAX_NOTIFICATIONS = 20;

function generateNotificationId(): string {
  if (typeof crypto !== "undefined" && typeof crypto.randomUUID === "function") {
    return crypto.randomUUID();
  }
  return `${Date.now()}-${Math.random().toString(36).slice(2, 10)}`;
}

interface NotificationState {
  notifications: NotificationItem[];
  addNotification: (event: NotificationInput) => void;
  markAllRead: () => void;
  clearAll: () => void;
}

export const useNotificationStore = create<NotificationState>()(
  persist(
    (set) => ({
      notifications: [],

      addNotification: (event: NotificationInput) => {
        const newItem: NotificationItem = {
          id: event.id ?? generateNotificationId(),
          type: event.type || "notification",
          title: event.title || "",
          message: event.message || "",
          order_id: event.order_id || "",
          created_at: event.created_at || new Date().toISOString(),
          read: false,
        };

        set((state) => ({
          notifications: [newItem, ...state.notifications].slice(0, MAX_NOTIFICATIONS),
        }));
      },

      markAllRead: () => {
        set((state) => ({
          notifications: state.notifications.map((item) =>
            item.read ? item : { ...item, read: true }
          ),
        }));
      },

      clearAll: () => {
        set({ notifications: [] });
      },
    }),
    {
      name: "foodeli_notifications",
      storage: createJSONStorage(() => localStorage),
      partialize: (state) => ({ notifications: state.notifications }),
    }
  )
);
