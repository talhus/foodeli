import Link from "next/link";
import { Store } from "@/types/api";
import { Card, CardHeader, CardTitle, CardDescription, CardFooter } from "@/components/ui/card";
import { buttonVariants } from "@/components/ui/button";
import { cn } from "@/lib/utils";
import { Store as StoreIcon, MapPin } from "lucide-react";

interface StoreCardProps {
  store: Store;
}

export function StoreCard({ store }: StoreCardProps) {
  return (
    <Link
      href={`/stores/${store.id}`}
      className="block group rounded-xl focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-2"
    >
      <Card className="h-full cursor-pointer transition-all hover:shadow-md hover:border-primary/50">
        <CardHeader className="p-5 pb-3">
          <div className="flex items-center justify-between">
            <div className="flex h-10 w-10 items-center justify-center rounded-lg bg-primary/10 text-primary">
              <StoreIcon className="h-5 w-5" />
            </div>
          </div>
          <CardTitle className="text-base mt-2">{store.name}</CardTitle>
          <CardDescription className="flex items-center gap-1 text-xs">
            <MapPin className="h-3 w-3 shrink-0" />
            <span className="truncate">{store.address}</span>
          </CardDescription>
        </CardHeader>
        <CardFooter className="p-5 pt-0">
          <span
            className={cn(
              buttonVariants({ variant: "outline", size: "sm" }),
              "w-full text-xs group-hover:bg-accent group-hover:text-accent-foreground"
            )}
          >
            View Menu
          </span>
        </CardFooter>
      </Card>
    </Link>
  );
}
